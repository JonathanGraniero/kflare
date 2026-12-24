/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"fmt"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// The label and annotations by which an installation publishes its scope on
// its leader election Lease: the label marks the Lease, and the annotations
// hold the scope in the syntax of --watch-namespaces and --watch-selector.
const (
	watchScopeLabel           = "kflare.dev/watch-scope"
	watchNamespacesAnnotation = "kflare.dev/watch-namespaces"
	watchSelectorAnnotation   = "kflare.dev/watch-selector"
)

// The reasons of the Warning Events InstallationCheck records on its Lease.
const (
	// reasonOverlappingInstallation reports another installation whose scope
	// overlaps this one's.
	reasonOverlappingInstallation = "OverlappingInstallation"
	// reasonSharedLeaderElection reports, on a standby, that the Lease it
	// waits for is held by an installation with another scope.
	reasonSharedLeaderElection = "SharedLeaderElection"
)

var conflictingInstallations = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "kflare_conflicting_installations",
	Help: "Other kflare installations this one conflicts with, as their leader election Leases publish their " +
		"scopes: on the leader, those whose scope overlaps its own; on a standby, 1 when the Lease it waits for is " +
		"held by an installation with another scope.",
})

func init() {
	metrics.Registry.MustRegister(conflictingInstallations)
}

//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch

// InstallationCheck publishes an installation's scope on its leader election
// Lease while it leads, and warns, with a Warning Event on the Lease, a log
// line and kflare_conflicting_installations, of what another installation's
// published scope says:
//
//   - On the leader: another installation, holding a Lease of its own, whose
//     scope overlaps this one's (WatchScope.overlaps). Both reconcile the
//     resources both select.
//   - On a standby: the Lease it waits for is held by an installation with
//     another scope, which shares its leader election ID. This one then
//     manages nothing for as long as the other runs.
//
// It warns of each conflict once, when it starts or changes, and checks again
// every Interval, so that an installation that started first learns of the
// one that started after it. A Lease that nobody holds, or whose holder has
// not renewed it in time, is left out: its installation is gone, or is
// handing over. A cmd/main.go with leader election adds one to the manager.
type InstallationCheck struct {
	// Client reads and patches Leases past the manager's cache: caching every
	// Lease in the cluster, the nodes' included, would watch them all.
	Client client.Client
	Scope  WatchScope
	// Lease is the installation's leader election Lease.
	Lease types.NamespacedName
	// Interval is how long it waits between checks.
	Interval time.Duration
	// Elected closes once the manager leads (manager.Manager's Elected).
	Elected <-chan struct{}

	// reported holds the message of each conflict last reported, by the Lease
	// of the installation it is with.
	reported map[types.NamespacedName]string
}

// NeedLeaderElection is false: a standby checks the Lease it waits for.
func (c *InstallationCheck) NeedLeaderElection() bool {
	return false
}

// Start checks once the manager leads, and every Interval, until ctx ends.
func (c *InstallationCheck) Start(ctx context.Context) error {
	ticker := time.NewTicker(c.Interval)
	defer ticker.Stop()
	elected, leading := c.Elected, false
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-elected:
			// A nil channel is never ready: this case runs once.
			elected, leading = nil, true
		case <-ticker.C:
		}
		if err := c.check(ctx, leading); err != nil {
			ctrl.Log.WithName("installations").Error(err, "Unable to check for other kflare installations")
		}
	}
}

// check publishes the scope and looks for installations it overlaps, when
// leading, and otherwise checks the scope its Lease's holder published.
func (c *InstallationCheck) check(ctx context.Context, leading bool) error {
	own := &coordinationv1.Lease{}
	if err := c.Client.Get(ctx, c.Lease, own); err != nil {
		// Leader election has not created it yet.
		return client.IgnoreNotFound(err)
	}
	conflicts := map[types.NamespacedName]string{}
	if !leading {
		if held(own) && publishes(own) && !c.publishedBy(own) {
			holder, err := publishedScope(own)
			if err != nil {
				return err
			}
			conflicts[c.Lease] = fmt.Sprintf("Lease %s, which this kflare installation's leader election waits for, "+
				"is held by an installation with another scope (%s), so this one (%s) manages nothing while it "+
				"runs: give each installation a leaderElectionID of its own", c.Lease, holder, c.Scope)
		}
		c.report(own, conflicts)
		return nil
	}
	if !c.publishedBy(own) {
		patch := client.MergeFrom(own.DeepCopy())
		metav1.SetMetaDataLabel(&own.ObjectMeta, watchScopeLabel, "true")
		for key, value := range c.Scope.scopeAnnotations() {
			metav1.SetMetaDataAnnotation(&own.ObjectMeta, key, value)
		}
		if err := c.Client.Patch(ctx, own, patch); err != nil {
			return err
		}
	}
	leases := &coordinationv1.LeaseList{}
	if err := c.Client.List(ctx, leases, client.HasLabels{watchScopeLabel}); err != nil {
		return err
	}
	for i := range leases.Items {
		lease := &leases.Items[i]
		key := client.ObjectKeyFromObject(lease)
		if key == c.Lease || !held(lease) {
			continue
		}
		other, err := publishedScope(lease)
		if err != nil {
			ctrl.Log.WithName("installations").Error(err, "Unable to read the scope another kflare installation "+
				"published", "lease", key)
			continue
		}
		if c.Scope.overlaps(other) {
			conflicts[key] = fmt.Sprintf("The scope of the kflare installation holding Lease %s (%s) overlaps "+
				"this installation's (%s): both reconcile any resource or CloudflareAccount that both select. "+
				"Give each installation namespaces or a selector that the other's leaves out", key, other, c.Scope)
		}
	}
	c.report(own, conflicts)
	return nil
}

// report sets kflare_conflicting_installations to how many conflicts there
// are, and logs and records a Warning Event on own of each one it did not
// report last time.
func (c *InstallationCheck) report(own *coordinationv1.Lease, conflicts map[types.NamespacedName]string) {
	conflictingInstallations.Set(float64(len(conflicts)))
	for key, message := range conflicts {
		if c.reported[key] == message {
			continue
		}
		reason := reasonOverlappingInstallation
		if key == c.Lease {
			// Only a standby reports its own Lease.
			reason = reasonSharedLeaderElection
		}
		ctrl.Log.WithName("installations").Error(nil, message, "reason", reason)
		recordWarning(own, reason, "CheckScope", message)
	}
	c.reported = conflicts
}

// publishedBy reports whether lease publishes the scope c's installation has.
func (c *InstallationCheck) publishedBy(lease *coordinationv1.Lease) bool {
	if !publishes(lease) {
		return false
	}
	for key, value := range c.Scope.scopeAnnotations() {
		if got, ok := lease.Annotations[key]; !ok || got != value {
			return false
		}
	}
	return true
}

// publishes reports whether lease carries an installation's scope.
func publishes(lease *coordinationv1.Lease) bool {
	_, ok := lease.Labels[watchScopeLabel]
	return ok
}

// publishedScope returns the scope that lease publishes.
func publishedScope(lease *coordinationv1.Lease) (WatchScope, error) {
	return NewWatchScope(lease.Annotations[watchNamespacesAnnotation], lease.Annotations[watchSelectorAnnotation],
		nil)
}

// held reports whether someone holds lease, and renewed it within its
// duration.
func held(lease *coordinationv1.Lease) bool {
	spec := lease.Spec
	if spec.HolderIdentity == nil || *spec.HolderIdentity == "" || spec.RenewTime == nil ||
		spec.LeaseDurationSeconds == nil {
		return false
	}
	return time.Now().Before(spec.RenewTime.Add(time.Duration(*spec.LeaseDurationSeconds) * time.Second))
}
