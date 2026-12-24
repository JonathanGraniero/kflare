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
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

var _ = Describe("InstallationCheck", func() {
	ctx := context.Background()
	const namespace = "installation-check"

	BeforeEach(func() {
		err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: namespace}})
		Expect(err == nil || apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
	})

	// scope returns the annotations by which an installation of namespaces
	// and selector publishes its scope.
	scope := func(namespaces, selector string) map[string]string {
		return map[string]string{watchNamespacesAnnotation: namespaces, watchSelectorAnnotation: selector}
	}

	// createLease creates the Lease name, which holder renewed at renewed for
	// 15 seconds, publishing published when it is not nil.
	createLease := func(name, holder string, renewed time.Time, published map[string]string) types.NamespacedName {
		GinkgoHelper()
		lease := &coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Annotations: published},
			Spec: coordinationv1.LeaseSpec{HolderIdentity: new(holder), LeaseDurationSeconds: new(int32(15)),
				RenewTime: new(metav1.NewMicroTime(renewed))},
		}
		if published != nil {
			lease.Labels = map[string]string{watchScopeLabel: "true"}
		}
		Expect(k8sClient.Create(ctx, lease)).To(Succeed())
		key := client.ObjectKeyFromObject(lease)
		DeferCleanup(forceDelete, ctx, &coordinationv1.Lease{}, key)
		return key
	}

	// update changes the Lease at key as change does.
	update := func(key types.NamespacedName, change func(lease *coordinationv1.Lease)) {
		GinkgoHelper()
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
		change(lease)
		Expect(k8sClient.Update(ctx, lease)).To(Succeed())
	}

	It("publishes its scope as the leader, and warns of the held Leases whose scope overlaps it, once", func() {
		now := time.Now()
		own := createLease("own", "me", now, nil)
		createLease("released", "", now, scope("", ""))
		createLease("expired", "gone", now.Add(-time.Minute), scope("", ""))
		createLease("unreadable", "other", now, scope("", "team in ("))
		createLease("unpublished", "other", now, nil)
		createLease("disjoint", "other", now, scope("", "team=b"))
		createLease("overlapping", "other", now, scope(namespace+",other", "tier=web"))
		log := newEventLog()
		check := &InstallationCheck{Client: k8sClient, Scope: mustWatchScope(namespace, "team=a", nil), Lease: own}

		Expect(check.check(ctx, true)).To(Succeed())
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, own, lease)).To(Succeed())
		Expect(lease.Labels).To(HaveKeyWithValue(watchScopeLabel, "true"))
		Expect(lease.Annotations).To(Equal(scope(namespace, "team=a")))
		Expect(log.all()).To(ConsistOf("Warning " + reasonOverlappingInstallation + " The scope of the kflare " +
			"installation holding Lease installation-check/overlapping (namespaces installation-check, other, " +
			"resources matching tier=web) overlaps this installation's (namespaces installation-check, resources " +
			"matching team=a): both reconcile any resource or CloudflareAccount that both select. Give each " +
			"installation namespaces or a selector that the other's leaves out"))
		Expect(conflicts()).To(Equal(1.0))

		By("warning of it once only, and of a new one when it starts")
		Expect(check.check(ctx, true)).To(Succeed())
		Expect(log.all()).To(HaveLen(1))
		unchanged := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, own, unchanged)).To(Succeed())
		Expect(unchanged.ResourceVersion).To(Equal(lease.ResourceVersion), "it wrote a scope its Lease publishes")
		update(own, func(lease *coordinationv1.Lease) { lease.Annotations = nil })
		createLease("another", "other", now, scope("", ""))
		Expect(check.check(ctx, true)).To(Succeed())
		Expect(log.all()).To(HaveLen(2))
		Expect(log.all()[1]).To(ContainSubstring("Lease installation-check/another (every namespace, every resource)"))
		Expect(conflicts()).To(Equal(2.0))
		Expect(k8sClient.Get(ctx, own, lease)).To(Succeed())
		Expect(lease.Annotations).To(Equal(scope(namespace, "team=a")), "it did not publish its scope again")
	})

	It("publishes what its Lease lacks of its scope", func() {
		now := time.Now()
		unlabelled := createLease("unlabelled", "me", now, nil)
		update(unlabelled, func(lease *coordinationv1.Lease) { lease.Annotations = scope(namespace, "team=a") })
		check := &InstallationCheck{Client: k8sClient, Scope: mustWatchScope(namespace, "team=a", nil),
			Lease: unlabelled}
		Expect(check.check(ctx, true)).To(Succeed())
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, unlabelled, lease)).To(Succeed())
		Expect(lease.Labels).To(HaveKeyWithValue(watchScopeLabel, "true"))

		bare := createLease("bare", "me", now, map[string]string{})
		check = &InstallationCheck{Client: k8sClient, Scope: WatchScope{}, Lease: bare}
		Expect(check.check(ctx, true)).To(Succeed())
		Expect(k8sClient.Get(ctx, bare, lease)).To(Succeed())
		Expect(lease.Annotations).To(Equal(scope("", "")))
	})

	It("warns, as a standby, only of a held Lease whose holder published another scope", func() {
		key := createLease("standby", "", time.Now(), scope("team-a", "kflare.dev/instance=a"))
		log := newEventLog()
		check := &InstallationCheck{Client: k8sClient, Scope: mustWatchScope("team-b", "kflare.dev/instance=b", nil),
			Lease: key}

		By("leaving a Lease nobody holds alone")
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(log.all()).To(BeEmpty())
		Expect(conflicts()).To(BeZero())

		By("warning once of a holder with another scope")
		update(key, func(lease *coordinationv1.Lease) {
			lease.Spec.HolderIdentity = new("other")
			lease.Spec.RenewTime = new(metav1.NowMicro())
		})
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(log.all()).To(ConsistOf("Warning " + reasonSharedLeaderElection + " Lease installation-check/standby, " +
			"which this kflare installation's leader election waits for, is held by an installation with another " +
			"scope (namespaces team-a, resources matching kflare.dev/instance=a), so this one (namespaces team-b, " +
			"resources matching kflare.dev/instance=b) manages nothing while it runs: give each installation a " +
			"leaderElectionID of its own"))
		Expect(conflicts()).To(Equal(1.0))
		lease := &coordinationv1.Lease{}
		Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
		Expect(lease.Annotations).To(Equal(scope("team-a", "kflare.dev/instance=a")), "a standby published its scope")

		By("leaving a holder with its scope alone, as another replica of its release")
		update(key, func(lease *coordinationv1.Lease) { lease.Annotations = scope("team-b", "kflare.dev/instance=b") })
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(conflicts()).To(BeZero())

		By("leaving a holder that publishes no scope alone, as an earlier release")
		update(key, func(lease *coordinationv1.Lease) {
			lease.Labels = nil
			lease.Annotations = scope("team-a", "kflare.dev/instance=a")
		})
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(conflicts()).To(BeZero())
		Expect(log.all()).To(HaveLen(1))
	})

	It("does nothing before leader election creates its Lease", func() {
		log := newEventLog()
		check := &InstallationCheck{Client: k8sClient, Scope: WatchScope{},
			Lease: types.NamespacedName{Namespace: namespace, Name: "missing"}}
		Expect(check.check(ctx, true)).To(Succeed())
		Expect(check.check(ctx, false)).To(Succeed())
		Expect(log.all()).To(BeEmpty())
	})

	DescribeTable("held",
		// renewedAgo is nil for a Lease never renewed: Entry's arguments are
		// built with the tree, long before the spec runs.
		func(holder *string, duration *int32, renewedAgo *time.Duration, want bool) {
			spec := coordinationv1.LeaseSpec{HolderIdentity: holder, LeaseDurationSeconds: duration}
			if renewedAgo != nil {
				spec.RenewTime = new(metav1.NewMicroTime(time.Now().Add(-*renewedAgo)))
			}
			Expect(held(&coordinationv1.Lease{Spec: spec})).To(Equal(want))
		},
		Entry("a Lease renewed within its duration", new("a"), new(int32(15)), new(time.Duration(0)), true),
		Entry("without a holder", nil, new(int32(15)), new(time.Duration(0)), false),
		Entry("released", new(""), new(int32(15)), new(time.Duration(0)), false),
		Entry("never renewed", new("a"), new(int32(15)), nil, false),
		Entry("without a duration", new("a"), nil, new(time.Duration(0)), false),
		Entry("renewed longer ago than its duration", new("a"), new(int32(15)), new(16*time.Second), false),
	)
})
