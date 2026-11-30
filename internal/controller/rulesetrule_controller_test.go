/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/rulesets"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// The shared rule controller's specs, for the paths the generated kinds'
// tables leave to it (rulesetrule_specs_test.go): waiting for the Zone, the
// credentials, drift, the order of the rules of every namespace sharing a
// zone, errors, deletion's edge cases, the CRD's shared fields, peers, the
// Zone mapper and the production client. They run WAFCustomRule, a generated
// rule kind, in envtest against fakeRulesetAPI (rulesetrule_test.go), the
// in-memory Rulesets API that follows the live API's behavior. Its zone,
// rulesTestZone, is the zone ID of the Zones created here.
var _ = Describe("Rule controller", func() {
	const (
		ns          = "default"
		otherNS     = "kube-public"
		zoneCRName  = "waf-test-zone"
		accountName = "waf-test-account"
		secretName  = "waf-test-api-token"
	)

	ctx := context.Background()
	var fake *fakeRulesetAPI
	var r *WAFCustomRuleReconciler

	key := func(name string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }

	createAccount := func(ready bool) {
		acct := &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID:      "acct-waf",
				TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: secretName, Namespace: ns, Key: "CF_API_TOKEN"},
			},
		}
		Expect(k8sClient.Create(ctx, acct)).To(Succeed())
		if ready {
			acct.Status.Conditions = []metav1.Condition{{
				Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Validated", LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, acct)).To(Succeed())
		}
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
			Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
		})).To(Succeed())
	}

	// createZone creates a Zone in namespace; with a zone ID it is ready and
	// synced with that Cloudflare zone.
	createZone := func(namespace, zoneID string) {
		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: zoneCRName, Namespace: namespace},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef: corev1.LocalObjectReference{Name: accountName},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{
					Name: "waf-example.com",
				},
			},
		}
		Expect(k8sClient.Create(ctx, zone)).To(Succeed())
		if zoneID != "" {
			zone.Status.CloudflareMetadata.ZoneID = zoneID
			zone.Status.Conditions = []metav1.Condition{{
				Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Synced", LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, zone)).To(Succeed())
		}
	}

	// createRule creates a block rule for /<name> that already carries the
	// finalizer; change adjusts its spec first.
	createRule := func(namespace, name string, change func(*cloudflarev1alpha1.WAFCustomRuleSpec)) {
		rule := &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneCRName},
					Expression:  `http.request.uri.path eq "/` + name + `"`,
					Description: "block /" + name,
				},
				Action: "block",
			},
		}
		if change != nil {
			change(&rule.Spec)
		}
		Expect(k8sClient.Create(ctx, rule)).To(Succeed())
	}

	getRule := func(k types.NamespacedName) *cloudflarev1alpha1.WAFCustomRule {
		rule := &cloudflarev1alpha1.WAFCustomRule{}
		Expect(k8sClient.Get(ctx, k, rule)).To(Succeed())
		return rule
	}
	readyCondition := func(k types.NamespacedName) metav1.Condition {
		cond := meta.FindStatusCondition(getRule(k).Status.Conditions, cloudflarev1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil(), "no Ready condition")
		return *cond
	}
	reconcileRule := func(k types.NamespacedName) (ctrl.Result, error) {
		return r.Reconcile(ctx, reconcile.Request{NamespacedName: k})
	}
	// cloudflareRule is the rule fake Cloudflare holds for the resource at k.
	cloudflareRule := func(k types.NamespacedName) fakeRule {
		rule, ok := fake.entrypoint().rule(rulesetRuleRef("", "WAFCustomRule", k.Namespace, k.Name))
		Expect(ok).To(BeTrue(), "Cloudflare has no rule for %s", k)
		return rule
	}
	// order lists the resources whose rules fake Cloudflare holds, in order.
	order := func() []string {
		var names []string
		for _, rule := range fake.entrypoint().rules {
			for _, k := range []types.NamespacedName{key("a"), key("b"), {Name: "c", Namespace: otherNS}} {
				if rule.ref() == rulesetRuleRef("", "WAFCustomRule", k.Namespace, k.Name) {
					names = append(names, k.Name)
				}
			}
		}
		return names
	}

	BeforeEach(func() {
		fake = newFakeRulesetAPI()
		r = &WAFCustomRuleReconciler{
			Client: k8sClient,
			Scheme: k8sClient.Scheme(),
			NewRulesetRuleAPI: func(string) (RulesetRuleAPI, error) {
				return fake.api(), nil
			},
		}
	})

	AfterEach(func() {
		for _, k := range []types.NamespacedName{key("a"), key("b"), {Name: "c", Namespace: otherNS}} {
			forceDelete(ctx, &cloudflarev1alpha1.WAFCustomRule{}, k)
		}
		forceDelete(ctx, &cloudflarev1alpha1.Zone{}, key(zoneCRName))
		forceDelete(ctx, &cloudflarev1alpha1.Zone{}, types.NamespacedName{Name: zoneCRName, Namespace: otherNS})
		forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: accountName})
		forceDelete(ctx, &corev1.Secret{}, key(secretName))
	})

	readyEnv := func() {
		createAccount(true)
		createZone(ns, rulesTestZone)
	}

	Describe("Reconcile", func() {
		It("returns no error when the resource does not exist", func() {
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
		})

		It("adds the finalizer on the first reconcile without calling Cloudflare", func() {
			fake.before = func(method string) { Fail("Cloudflare was called: " + method) }
			rule := &cloudflarev1alpha1.WAFCustomRule{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns},
				Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
					RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
						ZoneRef: corev1.LocalObjectReference{Name: zoneCRName}, Expression: "true",
					},
					Action: "block",
				},
			}
			Expect(k8sClient.Create(ctx, rule)).To(Succeed())
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(getRule(key("a")).Finalizers).To(ContainElement(reconciler.Finalizer))
		})

		DescribeTable("waits for its Zone without calling Cloudflare",
			func(setup func(), reason string) {
				fake.before = func(method string) { Fail("Cloudflare was called: " + method) }
				setup()
				createRule(ns, "a", nil)
				result, err := reconcileRule(key("a"))
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue(), "the Zone watch re-triggers this reconcile")
				Expect(readyCondition(key("a")).Status).To(Equal(metav1.ConditionFalse))
				Expect(readyCondition(key("a")).Reason).To(Equal(reason))
			},
			Entry("when the Zone is missing", func() {}, "ZoneNotFound"),
			Entry("when the Zone is not ready", func() {
				createAccount(true)
				createZone(ns, "")
			}, "ZoneNotReady"),
		)

		It("retries after a minute when the account is not ready", func() {
			createAccount(false)
			createZone(ns, rulesTestZone)
			createRule(ns, "a", nil)
			result, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
			Expect(readyCondition(key("a")).Reason).To(Equal("AccountNotReady"))
		})

		It("reports InvalidToken when no Cloudflare client can be built", func() {
			readyEnv()
			createRule(ns, "a", nil)
			r.NewRulesetRuleAPI = func(string) (RulesetRuleAPI, error) { return RulesetRuleAPI{}, errors.New("bad token") }
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(readyCondition(key("a")).Reason).To(Equal("InvalidToken"))
		})

		It("rewrites a rule changed outside kflare, keeping its ID", func() {
			readyEnv()
			createRule(ns, "a", nil)
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			ruleID := cloudflareRule(key("a")).id()
			for _, rule := range fake.entrypoint().rules {
				rule["action"] = "managed_challenge"
			}

			_, err = reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			rule := cloudflareRule(key("a"))
			Expect(rule.id()).To(Equal(ruleID))
			Expect(rule).To(HaveKeyWithValue("action", "block"))
			Expect(getRule(key("a")).Status.CloudflareMetadata.Version).To(Equal("2"))
		})

		It("keeps the rules of every namespace sharing the zone in priority order", func() {
			readyEnv()
			createZone(otherNS, rulesTestZone)
			createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 10 })
			createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
			createRule(otherNS, "c", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 5 })

			for _, k := range []types.NamespacedName{key("a"), key("b"), {Name: "c", Namespace: otherNS}} {
				result, err := reconcileRule(k)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue(), "a new rule is placed, not moved")
			}
			Expect(order()).To(Equal([]string{"b", "c", "a"}))

			By("moving the rules when a priority changes, and checking again shortly")
			before := corrections("WAFCustomRule")
			rule := getRule(key("a"))
			rule.Spec.Priority = 0
			Expect(k8sClient.Update(ctx, rule)).To(Succeed())
			result, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(rulesetRuleRecheckInterval))
			Expect(order()).To(Equal([]string{"a", "b", "c"}))
			Expect(fake.writes).To(Equal(3), "moving rules does not rewrite them")
			Expect(corrections("WAFCustomRule")).To(Equal(before), "a changed spec is no drift")
		})

		It("writes the rules of one zone and phase one at a time when it reconciles several at once, in order", func() {
			readyEnv()
			createZone(otherNS, rulesTestZone)
			// Their priorities give the order n1 to n6, which they are created
			// out of, in two namespaces sharing the zone.
			names := []string{"n4", "n1", "n6", "n3", "n5", "n2"}
			keys := map[string]types.NamespacedName{}
			for i, name := range names {
				k := key(name)
				if i%2 == 1 {
					k.Namespace = otherNS
				}
				keys[name] = k
				createRule(k.Namespace, name, func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) {
					spec.Priority = int32(name[1] - '0')
				})
				DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.WAFCustomRule{}, k)
			}
			inOrder := func() []string {
				var out []string
				for _, rule := range fake.entrypoint().rules {
					for name, k := range keys {
						if rule.ref() == rulesetRuleRef("", "WAFCustomRule", k.Namespace, k.Name) {
							out = append(out, name)
						}
					}
				}
				return out
			}
			// reconcileAll reconciles the resources names at once, and returns
			// how many moved rules.
			reconcileAll := func(names ...string) int {
				var wg sync.WaitGroup
				var moved atomic.Int32
				for _, name := range names {
					wg.Go(func() {
						defer GinkgoRecover()
						result, err := reconcileRule(keys[name])
						Expect(err).NotTo(HaveOccurred())
						if result.RequeueAfter == rulesetRuleRecheckInterval {
							moved.Add(1)
						}
					})
				}
				wg.Wait()
				return int(moved.Load())
			}

			fake.latency = 10 * time.Millisecond
			Expect(reconcileAll(names...)).To(BeZero(),
				"a rule written from a read no other write made stale is placed, not moved")
			Expect(fake.mostInFlight).To(Equal(1), "no call to the entry point started while another was under way")
			Expect(inOrder()).To(Equal([]string{"n1", "n2", "n3", "n4", "n5", "n6"}))
			Expect(fake.moves).To(BeZero())
			for _, k := range keys {
				Expect(readyCondition(k).Reason).To(Equal("Synced"))
			}

			By("deleting some while another changes places, all at once")
			for _, name := range []string{"n2", "n5"} {
				Expect(k8sClient.Delete(ctx, getRule(keys[name]))).To(Succeed())
			}
			rule := getRule(keys["n6"])
			rule.Spec.Priority = 0
			Expect(k8sClient.Update(ctx, rule)).To(Succeed())
			fake.mostInFlight = 0
			reconcileAll("n2", "n5", "n6", "n1", "n3", "n4")
			Expect(fake.mostInFlight).To(Equal(1))
			Expect(inOrder()).To(Equal([]string{"n6", "n1", "n3", "n4"}))
			Expect(rulesetLocks.held()).To(BeZero())
		})

		It("counts putting rules back in order, after someone moved them, as a correction", func() {
			readyEnv()
			createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 10 })
			createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
			for _, k := range []types.NamespacedName{key("a"), key("b")} {
				_, err := reconcileRule(k)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(order()).To(Equal([]string{"b", "a"}))

			rules := fake.entrypoint().rules
			rules[0], rules[1] = rules[1], rules[0]
			before := corrections("WAFCustomRule")
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(order()).To(Equal([]string{"b", "a"}))
			Expect(corrections("WAFCustomRule")).To(Equal(before + 1))
		})

		It("checks the order again shortly after moving rules, whatever the drift check interval", func() {
			readyEnv()
			createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 10 })
			createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
			for _, k := range []types.NamespacedName{key("a"), key("b")} {
				_, err := reconcileRule(k)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(order()).To(Equal([]string{"b", "a"}))

			turnOnDriftChecks()
			rule := getRule(key("a"))
			rule.Spec.Priority = 0
			Expect(k8sClient.Update(ctx, rule)).To(Succeed())
			result, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(rulesetRuleRecheckInterval))
			Expect(order()).To(Equal([]string{"a", "b"}))

			By("going back to drift checks once the order holds")
			result, err = reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically("~", driftCheckTestInterval, driftCheckTestSpread))
		})

		It("leaves a paused rule where it is while it orders the others, and orders it again once unpaused", func() {
			readyEnv()
			createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 10 })
			createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
			for _, k := range []types.NamespacedName{key("a"), key("b")} {
				_, err := reconcileRule(k)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(order()).To(Equal([]string{"b", "a"}))

			By("keeping b after a, where it was moved outside kflare while paused")
			setPaused(ctx, getRule(key("b")), true)
			rules := fake.entrypoint().rules
			rules[0], rules[1] = rules[1], rules[0]
			result, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue(), "nothing was moved")
			Expect(order()).To(Equal([]string{"a", "b"}))
			Expect(fake.moves).To(BeZero())

			By("moving the rules back into order once b is unpaused")
			setPaused(ctx, getRule(key("b")), false)
			result, err = reconcileRule(key("b"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(rulesetRuleRecheckInterval))
			Expect(order()).To(Equal([]string{"b", "a"}))
		})

		Describe("rules kflare wrote for resources the installation does not manage", func() {
			var recorder *events.FakeRecorder
			BeforeEach(func() {
				recorder = events.NewFakeRecorder(10)
				SetEventRecorder(recorder)
				DeferCleanup(func() { SetEventRecorder(nil) })
			})
			// recorded returns the Events recorded so far.
			recorded := func() []string {
				var all []string
				for len(recorder.Events) > 0 {
					all = append(all, <-recorder.Events)
				}
				return all
			}

			It("are left where they are, with a Warning Event", func() {
				readyEnv()
				// The rule of a resource in a namespace another installation watches.
				elsewhere := rulesetRuleRef("", "WAFCustomRule", "team-b", "block")
				fake.seed(blockRule(elsewhere, "/b"))
				createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 10 })
				_, err := reconcileRule(key("a"))
				Expect(err).NotTo(HaveOccurred())
				Expect(readyCondition(key("a")).Reason).To(Equal("Synced"))
				Expect(refs(fake.entrypoint().rules)).To(Equal([]string{elsewhere,
					rulesetRuleRef("", "WAFCustomRule", ns, "a")}))
				Expect(fake.moves).To(BeZero())
				Expect(recorded()).To(ContainElement(fmt.Sprintf("Warning OtherKflareRules Zone %q's %s phase also "+
					"holds rules that kflare wrote for resources this installation does not manage: another "+
					"installation's, which may run in another cluster, or rules kept by a deletion with the retain "+
					"policy. kflare orders this rule only among this installation's rules, and leaves those where "+
					"they are", zoneCRName, rulesTestPhase)))
			})

			Describe("of installations in other clusters that share the zone", func() {
				// One API server stands in for two clusters, each with a resource
				// default/a of its own: reconcileIn gives the resource the spec it
				// has in a cluster, and reconciles it as that cluster's
				// installation, whose instance ID installation carries.
				installation := func(id string) context.Context {
					scope, err := WatchScope{}.WithInstanceID(id)
					Expect(err).NotTo(HaveOccurred())
					return WithWatchScope(ctx, scope)
				}
				reconcileIn := func(installation context.Context, path string) {
					GinkgoHelper()
					rule := getRule(key("a"))
					rule.Spec.Expression, rule.Spec.Description = `http.request.uri.path eq "`+path+`"`, "block "+path
					Expect(k8sClient.Update(ctx, rule)).To(Succeed())
					_, err := r.Reconcile(installation, reconcile.Request{NamespacedName: key("a")})
					Expect(err).NotTo(HaveOccurred())
				}
				expressions := func() map[string]string {
					all := map[string]string{}
					for _, rule := range fake.entrypoint().rules {
						all[rule.ref()] = rule.text("expression")
					}
					return all
				}

				It("overwrite each other's rule when neither has an instance ID", func() {
					readyEnv()
					createRule(ns, "a", nil)
					reconcileIn(ctx, "/dev")
					reconcileIn(ctx, "/prod")
					Expect(expressions()).To(Equal(map[string]string{
						rulesetRuleRef("", "WAFCustomRule", ns, "a"): `http.request.uri.path eq "/prod"`,
					}))
				})

				It("keep a rule each with instance IDs of their own, and delete only their own", func() {
					readyEnv()
					createRule(ns, "a", nil)
					dev, prod := installation("dev"), installation("prod")
					devRef, prodRef := rulesetRuleRef("dev", "WAFCustomRule", ns, "a"),
						rulesetRuleRef("prod", "WAFCustomRule", ns, "a")

					reconcileIn(dev, "/dev")
					Expect(getRule(key("a")).Status.CloudflareMetadata.Ref).To(Equal(devRef))
					reconcileIn(prod, "/prod")
					Expect(getRule(key("a")).Status.CloudflareMetadata.Ref).To(Equal(prodRef))
					want := map[string]string{
						devRef:  `http.request.uri.path eq "/dev"`,
						prodRef: `http.request.uri.path eq "/prod"`,
					}
					Expect(expressions()).To(Equal(want))
					Expect(recorded()).To(ContainElement(ContainSubstring(reasonOtherKflareRules)), "prod sees dev's rule")

					By("leaving the other's rule as it is on every reconcile")
					writes := fake.writes
					reconcileIn(dev, "/dev")
					reconcileIn(prod, "/prod")
					Expect(expressions()).To(Equal(want))
					Expect(fake.writes).To(Equal(writes))
					Expect(fake.moves).To(BeZero())

					By("deleting only its own rule with the resource")
					Expect(k8sClient.Delete(ctx, getRule(key("a")))).To(Succeed())
					_, err := r.Reconcile(prod, reconcile.Request{NamespacedName: key("a")})
					Expect(err).NotTo(HaveOccurred())
					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("a"), &cloudflarev1alpha1.WAFCustomRule{}))).
						To(BeTrue())
					Expect(expressions()).To(Equal(map[string]string{devRef: `http.request.uri.path eq "/dev"`}))
				})

				It("orders the rules of an installation with an instance ID, and takes none for another's", func() {
					readyEnv()
					createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 2 })
					createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
					dev := installation("dev")
					for _, k := range []types.NamespacedName{key("a"), key("b")} {
						_, err := r.Reconcile(dev, reconcile.Request{NamespacedName: k})
						Expect(err).NotTo(HaveOccurred())
					}
					Expect(refs(fake.entrypoint().rules)).To(Equal([]string{
						rulesetRuleRef("dev", "WAFCustomRule", ns, "b"), rulesetRuleRef("dev", "WAFCustomRule", ns, "a")}))
					Expect(recorded()).NotTo(ContainElement(ContainSubstring(reasonOtherKflareRules)))
				})

				It("leaves the rules written before its instance ID was set, and writes its own", func() {
					readyEnv()
					createRule(ns, "a", nil)
					reconcileIn(ctx, "/a")
					unscoped := rulesetRuleRef("", "WAFCustomRule", ns, "a")
					before := cloudflareRule(key("a"))

					dev := installation("dev")
					reconcileIn(dev, "/a")
					Expect(refs(fake.entrypoint().rules)).To(Equal([]string{unscoped,
						rulesetRuleRef("dev", "WAFCustomRule", ns, "a")}))
					Expect(cloudflareRule(key("a"))).To(Equal(before), "the rule without an ID is unchanged")
					Expect(recorded()).To(ContainElement(ContainSubstring(reasonOtherKflareRules)))

					Expect(k8sClient.Delete(ctx, getRule(key("a")))).To(Succeed())
					_, err := r.Reconcile(dev, reconcile.Request{NamespacedName: key("a")})
					Expect(err).NotTo(HaveOccurred())
					Expect(refs(fake.entrypoint().rules)).To(Equal([]string{unscoped}))
				})
			})

			It("do not include the rules of its paused resources, of those being deleted, nor rules created "+
				"outside kflare", func() {
				readyEnv()
				fake.seed(blockRule("someone-else", "/x"))
				createRule(ns, "a", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 1 })
				createRule(ns, "b", func(spec *cloudflarev1alpha1.WAFCustomRuleSpec) { spec.Priority = 2 })
				for _, k := range []types.NamespacedName{key("a"), key("b")} {
					_, err := reconcileRule(k)
					Expect(err).NotTo(HaveOccurred())
				}

				By("knowing the rule of b while it is paused")
				setPaused(ctx, getRule(key("b")), true)
				_, err := reconcileRule(key("a"))
				Expect(err).NotTo(HaveOccurred())

				By("knowing it while b is deleted, until its rule is")
				setPaused(ctx, getRule(key("b")), false)
				Expect(k8sClient.Delete(ctx, getRule(key("b")))).To(Succeed())
				_, err = reconcileRule(key("a"))
				Expect(err).NotTo(HaveOccurred())

				Expect(refs(fake.entrypoint().rules)).To(ContainElements("someone-else",
					rulesetRuleRef("", "WAFCustomRule", ns, "b")))
				Expect(recorded()).NotTo(ContainElement(ContainSubstring(reasonOtherKflareRules)))
			})
		})

		It("sets TerminalError without requeueing when Cloudflare rejects the rule", func() {
			readyEnv()
			createRule(ns, "a", nil)
			fake.maxRules = 0
			result, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())
			Expect(readyCondition(key("a")).Reason).To(Equal("TerminalError"))
		})

		It("returns retryable errors for back-off", func() {
			readyEnv()
			createRule(ns, "a", nil)
			fake.errs["Phases.Get"] = errors.New("connection reset")
			_, err := reconcileRule(key("a"))
			Expect(err).To(MatchError("connection reset"))
			Expect(readyCondition(key("a")).Reason).To(Equal("APIError"))
		})
	})

	Describe("deletion", func() {
		// syncedRule creates rule a, lets the controller write it and deletes
		// the resource.
		syncedRule := func() {
			readyEnv()
			createRule(ns, "a", nil)
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Delete(ctx, getRule(key("a")))).To(Succeed())
		}
		expectGone := func() {
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("a"), &cloudflarev1alpha1.WAFCustomRule{}))).To(BeTrue())
		}

		It("finds the rule by its ref when its status was never written", func() {
			syncedRule()
			rule := getRule(key("a"))
			rule.Status.CloudflareMetadata = cloudflarev1alpha1.RulesetRuleCloudflareMetadata{}
			Expect(k8sClient.Status().Update(ctx, rule)).To(Succeed())
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.entrypoint().rules).To(BeEmpty())
			expectGone()
		})

		It("skips Cloudflare when the Zone resource is already gone", func() {
			syncedRule()
			forceDelete(ctx, &cloudflarev1alpha1.Zone{}, key(zoneCRName))
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.entrypoint().rules).To(HaveLen(1))
			expectGone()
		})

		It("skips Cloudflare for a rule that never reached it", func() {
			createAccount(true)
			createZone(ns, "")
			createRule(ns, "a", nil)
			fake.before = func(method string) { Fail("Cloudflare was called: " + method) }
			Expect(k8sClient.Delete(ctx, getRule(key("a")))).To(Succeed())
			_, err := reconcileRule(key("a"))
			Expect(err).NotTo(HaveOccurred())
			expectGone()
		})

		It("keeps the finalizer when Cloudflare fails, so deletion is retried", func() {
			syncedRule()
			fake.errs["Rules.Delete"] = errors.New("unavailable")
			_, err := reconcileRule(key("a"))
			Expect(err).To(MatchError("unavailable"))
			Expect(getRule(key("a")).Finalizers).To(ContainElement(reconciler.Finalizer))
		})

		It("keeps the finalizer when the credentials cannot be resolved or used", func() {
			syncedRule()
			r.NewRulesetRuleAPI = func(string) (RulesetRuleAPI, error) { return RulesetRuleAPI{}, errors.New("bad token") }
			_, err := reconcileRule(key("a"))
			Expect(err).To(MatchError("bad token"))

			forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: accountName})
			_, err = reconcileRule(key("a"))
			Expect(err).To(HaveOccurred())
			Expect(getRule(key("a")).Finalizers).To(ContainElement(reconciler.Finalizer))
		})

		It("does nothing for a rule without the finalizer", func() {
			result, err := r.rules().reconcileDelete(ctx, &cloudflarev1alpha1.WAFCustomRule{})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())
		})
	})

	Describe("Validation of the fields every rule kind shares", func() {
		create := func(change func(*cloudflarev1alpha1.WAFCustomRule)) error {
			rule := &cloudflarev1alpha1.WAFCustomRule{
				ObjectMeta: metav1.ObjectMeta{Name: "a", Namespace: ns},
				Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
					RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
						ZoneRef: corev1.LocalObjectReference{Name: zoneCRName}, Expression: "true",
					},
					Action: "block",
				},
			}
			change(rule)
			return k8sClient.Create(ctx, rule)
		}

		It("enables the rule by default", func() {
			Expect(create(func(*cloudflarev1alpha1.WAFCustomRule) {})).To(Succeed())
			Expect(*getRule(key("a")).Spec.Enabled).To(BeTrue())
		})

		DescribeTable("rejects an invalid spec",
			func(change func(*cloudflarev1alpha1.WAFCustomRule), message string) {
				Expect(create(change)).To(MatchError(ContainSubstring(message)))
			},
			Entry("an empty expression", func(rule *cloudflarev1alpha1.WAFCustomRule) {
				rule.Spec.Expression = ""
			}, "spec.expression"),
			Entry("an expression over 4096 characters", func(rule *cloudflarev1alpha1.WAFCustomRule) {
				rule.Spec.Expression = strings.Repeat("a", 4097)
			}, "spec.expression"),
			Entry("a description over 4096 characters", func(rule *cloudflarev1alpha1.WAFCustomRule) {
				rule.Spec.Description = strings.Repeat("a", 4097)
			}, "spec.description"),
		)
	})
})

var _ = Describe("Rule controller peers", func() {
	ctx := context.Background()

	// createRule creates a WAFCustomRule in namespace for the Zone zoneName.
	createRule := func(namespace, name, zoneName string, priority int32) {
		rule := &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef: corev1.LocalObjectReference{Name: zoneName}, Expression: "true", Priority: priority,
				},
				Action: "block",
			},
		}
		Expect(k8sClient.Create(ctx, rule)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.WAFCustomRule{}, client.ObjectKeyFromObject(rule))
	}
	// createZone creates a Zone in namespace whose status names zoneID.
	createZone := func(namespace, name, zoneID string) {
		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef: corev1.LocalObjectReference{Name: "peers-account"},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{
					Name: "peers-example.com",
				},
			},
		}
		Expect(k8sClient.Create(ctx, zone)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.Zone{}, client.ObjectKeyFromObject(zone))
		zone.Status.CloudflareMetadata.ZoneID = zoneID
		Expect(k8sClient.Status().Update(ctx, zone)).To(Succeed())
	}

	It("are the kind's rules for one Cloudflare zone in every namespace, but not those being deleted or paused", func() {
		createZone("default", "peers-zone", "zone-peers")
		createZone("kube-public", "peers-zone", "zone-peers")
		createZone("default", "peers-other-zone", "zone-elsewhere")
		createRule("default", "peers-a", "peers-zone", 3)
		createRule("kube-public", "peers-b", "peers-zone", 1)
		createRule("default", "peers-elsewhere", "peers-other-zone", 1)
		createRule("default", "peers-no-zone", "peers-missing-zone", 1)
		createRule("default", "peers-deleting", "peers-zone", 1)
		Expect(k8sClient.Delete(ctx, &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: metav1.ObjectMeta{Name: "peers-deleting", Namespace: "default"},
		})).To(Succeed())
		createRule("default", "peers-paused", "peers-zone", 1)
		setPaused(ctx, &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: metav1.ObjectMeta{Name: "peers-paused", Namespace: "default"},
		}, true)

		rules := (&WAFCustomRuleReconciler{Client: k8sClient}).rules()
		peers, known, err := rules.peers(ctx, "zone-peers", rulesets.PhaseHTTPRequestFirewallCustom)
		Expect(err).NotTo(HaveOccurred())
		Expect(peers).To(ConsistOf(
			rulesetRulePeer{
				ref: rulesetRuleRef("", "WAFCustomRule", "default", "peers-a"), priority: 3,
				namespace: "default", name: "peers-a", kind: "WAFCustomRule",
			},
			rulesetRulePeer{
				ref: rulesetRuleRef("", "WAFCustomRule", "kube-public", "peers-b"), priority: 1,
				namespace: "kube-public", name: "peers-b", kind: "WAFCustomRule",
			},
		))

		By("knowing the rules of all of them, whatever their zone, being deleted or paused")
		for _, k := range []types.NamespacedName{
			{Namespace: "default", Name: "peers-a"}, {Namespace: "kube-public", Name: "peers-b"},
			{Namespace: "default", Name: "peers-elsewhere"}, {Namespace: "default", Name: "peers-no-zone"},
			{Namespace: "default", Name: "peers-deleting"}, {Namespace: "default", Name: "peers-paused"},
		} {
			Expect(known).To(HaveKeyWithValue(rulesetRuleRef("", "WAFCustomRule", k.Namespace, k.Name), true),
				"%s", k)
		}
		Expect(known).NotTo(HaveKey(rulesetRuleRef("", "WAFCustomRule", "default", "peers-missing")))
	})

	It("returns the list error", func() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		rules := (&WAFCustomRuleReconciler{Client: k8sClient}).rules()
		_, _, err := rules.peers(cancelled, "zone-peers", rulesets.PhaseHTTPRequestFirewallCustom)
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("Rule controller mapper", func() {
	const ns = "default"
	ctx := context.Background()
	r := &WAFCustomRuleReconciler{}

	BeforeEach(func() {
		r.Client = k8sClient
		for name, zone := range map[string]string{"rcm-a": "rcm-zone", "rcm-b": "rcm-zone", "rcm-c": "rcm-other-zone"} {
			Expect(k8sClient.Create(ctx, &cloudflarev1alpha1.WAFCustomRule{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
					RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
						ZoneRef: corev1.LocalObjectReference{Name: zone}, Expression: "true",
					},
					Action: "block",
				},
			})).To(Succeed())
			DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.WAFCustomRule{}, types.NamespacedName{Name: name, Namespace: ns})
		}
	})

	request := func(name string) reconcile.Request {
		return reconcile.Request{NamespacedName: types.NamespacedName{Name: name, Namespace: ns}}
	}

	It("maps a Zone to every rule in it", func() {
		zone := &cloudflarev1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "rcm-zone", Namespace: ns}}
		Expect(r.rules().rulesForZone(ctx, zone)).To(ConsistOf(request("rcm-a"), request("rcm-b")))
	})

	It("ignores Zones in another namespace", func() {
		zone := &cloudflarev1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "rcm-zone", Namespace: "kube-public"}}
		Expect(r.rules().rulesForZone(ctx, zone)).To(BeEmpty())
	})

	It("returns nil when the list fails", func() {
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		zone := &cloudflarev1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: "rcm-zone", Namespace: ns}}
		Expect(r.rules().rulesForZone(cancelled, zone)).To(BeNil())
	})
})

var _ = Describe("defaultRulesetRuleAPI", func() {
	It("returns an error for an empty token", func() {
		_, err := defaultRulesetRuleAPI("")
		Expect(err).To(HaveOccurred())
	})

	It("returns cloudflare-go v7's rulesets services for a token", func() {
		api, err := defaultRulesetRuleAPI("token")
		Expect(err).NotTo(HaveOccurred())
		Expect(api.Phases).To(BeAssignableToTypeOf(&rulesets.PhaseService{}))
		Expect(api.Rulesets).To(BeAssignableToTypeOf(&rulesets.RulesetService{}))
		Expect(api.Rules).To(BeAssignableToTypeOf(&rulesets.RuleService{}))
	})
})
