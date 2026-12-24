/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

// startManager runs a manager for the rest of the spec, with what setup
// registers, so that a spec can check a kind's watches: they do nothing outside
// a running manager.
func startManager(ctx context.Context, setup func(mgr manager.Manager) error) {
	GinkgoHelper()
	startScopedManager(ctx, cfg, WatchScope{}, setup)
}

// startManagerWithCache is startManager with a cache set by opts, such as one
// whose Transform delays some events, as a cache that falls behind does.
func startManagerWithCache(ctx context.Context, opts cache.Options, setup func(mgr manager.Manager) error) {
	GinkgoHelper()
	runManager(ctx, cfg, WatchScope{}, opts, setup)
}

// startScopedManager runs, for the rest of the spec, a manager of an
// installation scoped by scope, as cmd/main.go sets one up, which calls the API
// server as the user of restConfig, with what setup registers.
func startScopedManager(ctx context.Context, restConfig *rest.Config, scope WatchScope,
	setup func(mgr manager.Manager) error) {
	GinkgoHelper()
	runManager(ctx, restConfig, scope, scope.CacheOptions(scheme.Scheme), setup)
}

// specCheckInterval is how often the specs' installations check the scopes
// other installations publish.
const specCheckInterval = 200 * time.Millisecond

// startElectedManager is startScopedManager with leader election on lease,
// and the InstallationCheck that cmd/main.go adds with it, checking every
// specCheckInterval. The manager releases the Lease when it stops, so that it
// does not stay held for a spec that follows.
func startElectedManager(ctx context.Context, restConfig *rest.Config, scope WatchScope,
	lease types.NamespacedName, setup func(mgr manager.Manager) error) {
	GinkgoHelper()
	leases, err := client.New(restConfig, client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	runManager(ctx, restConfig, scope, scope.CacheOptions(scheme.Scheme), func(mgr manager.Manager) error {
		check := &InstallationCheck{Client: leases, Scope: scope, Lease: lease, Interval: specCheckInterval,
			Elected: mgr.Elected()}
		if err := mgr.Add(check); err != nil {
			return err
		}
		return setup(mgr)
	}, func(options *manager.Options) {
		options.LeaderElection = true
		options.LeaderElectionNamespace = lease.Namespace
		options.LeaderElectionID = lease.Name
		options.LeaderElectionReleaseOnCancel = true
	})
}

// runManager runs a manager for the rest of the spec, with the cache opts sets,
// and the other options as configure sets them.
func runManager(ctx context.Context, restConfig *rest.Config, scope WatchScope, opts cache.Options,
	setup func(mgr manager.Manager) error, configure ...func(*manager.Options)) {
	GinkgoHelper()
	options := manager.Options{
		Controller:  config.Controller{SkipNameValidation: new(true)},
		Metrics:     metricsserver.Options{BindAddress: "0"},
		Cache:       opts,
		BaseContext: func() context.Context { return WithWatchScope(context.Background(), scope) },
	}
	for _, set := range configure {
		set(&options)
	}
	mgr, err := manager.New(restConfig, options)
	Expect(err).NotTo(HaveOccurred())
	Expect(setup(mgr)).To(Succeed())
	mgrCtx, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(stopped)
		Expect(mgr.Start(mgrCtx)).To(Succeed())
	}()
	DeferCleanup(func() {
		stop()
		<-stopped
	})
	Expect(mgr.GetCache().WaitForCacheSync(mgrCtx)).To(BeTrue())
}
