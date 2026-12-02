/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/rulesets"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/apiutil"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
	"github.com/JonathanGraniero/kflare/test/gitopshealth"
)

// The specs every generated rule kind runs. kflare-gen writes a table per rule
// kind (zz_generated.<kind>_test.go): its samples, each with the phase and the
// rule it asks for, edits of them, and a spec that sets every field.
// describeRuleKind runs them against fakeRulesetAPI: each sample's rule is
// written to its phase, as the generated conversion builds it; an idle
// reconcile writes nothing; each change updates the rule in place; deletion
// and the retain policy, and in a phase whose emptied entry point kflare
// deletes, the entry point and the peers; the Zone waiting for the kind's
// resources; every
// field converted; and the CRD: the immutable zoneRef and type, and the specs
// it refuses. The shared rule controller's other paths (waiting for the Zone,
// credentials, errors, ordering) are rulesetrule_controller_test.go's.

// ruleKindReconciler is a generated rule kind's reconciler.
type ruleKindReconciler interface {
	reconcile.Reconciler
	SetupWithManager(mgr ctrl.Manager) error
	rules() *rulesetRuleReconciler
}

// ruleSpecCase is one spec of a generated table.
type ruleSpecCase struct {
	what string
	// spec is the spec as JSON, zoneRef aside, which the specs set.
	spec string
	// sample is the sample whose resource a change edits.
	sample int
	// phase is the phase a sample's rule goes in. rule is the rule a sample
	// or a change asks for, as Cloudflare stores it, its ref aside.
	phase rulesets.Phase
	rule  string
	// message is what the CRD refuses an invalid spec, or a change of type,
	// with.
	message string
}

// ruleKindSpecs is a generated rule kind's table.
type ruleKindSpecs[O rulesetRuleObject] struct {
	kind          rulesetRuleKind
	newObject     func() O
	newReconciler func(c client.Client, newAPI func(string) (RulesetRuleAPI, error)) ruleKindReconciler
	// samples are valid specs: the entry's samples, one per phase, then its
	// tests; changes edit them; retypes are specs of another type, which the
	// first sample's resource may not take; invalid are specs the CRD refuses.
	samples, changes, retypes, invalid []ruleSpecCase
	// full are specs that set every field of the action parameters, which
	// the specs convert without the API server, which may refuse them: they
	// can hold several variants of a union at once.
	full []ruleSpecCase
	// conflicts are the entry's conflicts, the condition reason of each
	// error code: the table's own copy, which the kind's must match.
	conflicts map[int]string
}

// comparableStoredRule is a rule as fakeRulesetAPI stores it, without what
// Cloudflare sets or kflare derives (its ID, version, update time and ref) and
// without empty values, which Cloudflare treats as unset; what Cloudflare
// fills in for a rule that leaves it out counts as set.
func comparableStoredRule(rule fakeRule) any {
	out := rule.clone()
	out.fillDefaults()
	for _, key := range []string{"id", "version", "last_updated", "ref"} {
		delete(out, key)
	}
	return withoutEmpty(map[string]any(out))
}

// comparableJSONRule is a rule a table holds as JSON, as comparableStoredRule
// shows a stored one.
func comparableJSONRule(rule string) any {
	var out fakeRule
	Expect(json.Unmarshal([]byte(rule), &out)).To(Succeed())
	return comparableStoredRule(out)
}

// ruleSpecEnv is what describeRuleKind's specs share, for specs it leaves to a
// function of their own. fake returns the spec's fake, which each spec makes
// anew, and reconcile and peers go through the spec's reconciler.
type ruleSpecEnv[O rulesetRuleObject] struct {
	specs        ruleKindSpecs[O]
	ctx          context.Context
	kind, ns     string
	fake         func() *fakeRulesetAPI
	reconcile    func(name string) (ctrl.Result, error)
	peers        func(phase rulesets.Phase) ([]rulesetRulePeer, map[string]bool, error)
	object       func(name, spec string) O
	get          func(name string) O
	create       func(obj client.Object)
	createSynced func(name, spec string) O
	readyOf      func(name string) metav1.Condition
}

// describeRuleObserve covers observe mode (reconciler.Observed) for a rule
// kind: a rule kflare did not create, named by its ID, and the rule a resource
// wrote; what an observed resource reports, that it writes and moves nothing,
// and what a switch to manage takes over.
func describeRuleObserve[O rulesetRuleObject](e ruleSpecEnv[O]) {
	specs, ctx := e.specs, e.ctx
	sample := specs.samples[0]
	ref := func(name string) string { return rulesetRuleRef("", e.kind, e.ns, name) }
	// seedOutside gives the zone the sample's rule, written outside kflare,
	// and returns its ID.
	seedOutside := func() string {
		GinkgoHelper()
		e.fake().seedIn(sample.phase, specs.kind.definition(e.object("outside", sample.spec)))
		return e.fake().entrypointIn(sample.phase).rules[0].id()
	}
	// withAnnotations creates a resource named name with the sample's spec,
	// annotations and the finalizer, and reconciles it.
	withAnnotations := func(name string, annotations map[string]string) (ctrl.Result, error) {
		GinkgoHelper()
		obj := e.object(name, sample.spec)
		obj.SetFinalizers([]string{reconciler.Finalizer})
		obj.SetAnnotations(annotations)
		e.create(obj)
		return e.reconcile(name)
	}
	// respec gives the resource name spec, keeping its annotations.
	respec := func(name, spec string) {
		GinkgoHelper()
		current := e.get(name)
		updated := e.object(name, spec)
		updated.SetResourceVersion(current.GetResourceVersion())
		updated.SetFinalizers(current.GetFinalizers())
		updated.SetAnnotations(current.GetAnnotations())
		Expect(k8sClient.Update(ctx, updated)).To(Succeed())
	}
	observeByID := func(id string) map[string]string {
		return map[string]string{reconciler.ManagementPolicyAnnotation: reconciler.ManagementPolicyObserve,
			reconciler.RuleIDAnnotation: id}
	}

	Describe("observing", func() {
		It("observes a rule kflare did not create, named by its ID: InSync, then DriftDetected, writing nothing",
			func() {
				id := seedOutside()
				before := e.fake().entrypointIn(sample.phase).rules[0].clone()
				_, err := withAnnotations("observed", observeByID(id))
				Expect(err).NotTo(HaveOccurred())
				Expect(e.readyOf("observed").Status).To(Equal(metav1.ConditionTrue), e.readyOf("observed").Message)
				Expect(e.readyOf("observed").Reason).To(Equal(reasonInSync))
				metadata := e.get("observed").GetRulesetRuleStatus().CloudflareMetadata
				Expect(metadata.RuleID).To(Equal(id))
				Expect(metadata.ZoneID).To(Equal(rulesTestZone))
				Expect(metadata.Ref).To(BeEmpty(), "the rule holds no ref of this resource's")
				Expect(e.get("observed").GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))

				for _, change := range specs.changes {
					if change.sample != 0 {
						continue
					}
					respec("observed", change.spec)
					_, err = e.reconcile("observed")
					Expect(err).NotTo(HaveOccurred())
					ready := e.readyOf("observed")
					Expect(ready.Reason).To(Equal(reasonDriftDetected), change.what)
					Expect(changedSpecFields(sample.spec, change.spec)).To(ContainElements(differingFields(ready.Message)),
						"%s: the message names spec fields the change sets otherwise", change.what)
				}
				Expect(e.fake().writes).To(BeZero())
				Expect(e.fake().entrypointIn(sample.phase).rules).To(Equal([]fakeRule{before}))
			})

		It("reports NotFound without a rule of its own or a rule ID, and for an ID the phase lacks", func() {
			_, err := withAnnotations("without-id", maps.Clone(observeAnnotation))
			Expect(err).NotTo(HaveOccurred())
			Expect(e.readyOf("without-id").Reason).To(Equal(reasonNotFound))
			Expect(e.readyOf("without-id").Message).To(ContainSubstring(reconciler.RuleIDAnnotation))

			seedOutside()
			_, err = withAnnotations("missing", observeByID("no-such-rule"))
			Expect(err).NotTo(HaveOccurred())
			Expect(e.readyOf("missing").Reason).To(Equal(reasonNotFound))
			Expect(e.readyOf("missing").Message).To(ContainSubstring(`"no-such-rule"`))
			Expect(e.fake().writes).To(BeZero())
		})

		It("observes the rule it wrote once switched to observe: writes nothing, takes no place among the rules it "+
			"orders, and leaves the rule when deleted", func() {
			e.createSynced("written", sample.spec)
			writes := e.fake().writes
			setManagementPolicy(ctx, e.get("written"), reconciler.ManagementPolicyObserve)
			respec("written", specs.changes[slices.IndexFunc(specs.changes,
				func(c ruleSpecCase) bool { return c.sample == 0 })].spec)
			_, err := e.reconcile("written")
			Expect(err).NotTo(HaveOccurred())
			Expect(e.readyOf("written").Reason).To(Equal(reasonDriftDetected))
			Expect(e.get("written").GetRulesetRuleStatus().CloudflareMetadata.Ref).To(Equal(ref("written")))
			Expect(e.get("written").GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			Expect(e.fake().writes).To(Equal(writes))

			peers, known, err := e.peers(sample.phase)
			Expect(err).NotTo(HaveOccurred())
			Expect(peers).To(BeEmpty(), "an observed resource's rule is not ordered")
			Expect(known).To(HaveKey(ref("written")), "it is still this installation's rule")

			Expect(k8sClient.Delete(ctx, e.get("written"))).To(Succeed())
			_, err = e.reconcile("written")
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: "written", Namespace: e.ns},
				specs.newObject()))).To(BeTrue())
			_, kept := e.fake().entrypointIn(sample.phase).rule(ref("written"))
			Expect(kept).To(BeTrue())
			Expect(e.fake().writes).To(Equal(writes))
		})

		It("leaves a rule it names but did not create to its owner once switched to manage, and writes its own once "+
			"that rule is gone", func() {
			id := seedOutside()
			_, err := withAnnotations("named", observeByID(id))
			Expect(err).NotTo(HaveOccurred())
			setManagementPolicy(ctx, e.get("named"), reconciler.ManagementPolicyManage)
			result, err := e.reconcile("named")
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
			Expect(e.readyOf("named").Reason).To(Equal(reasonAlreadyExists))
			Expect(e.readyOf("named").Message).To(ContainSubstring("20023"))
			Expect(e.fake().writes).To(BeZero(), "no second rule")

			By("writing its own rule once the one it names is gone")
			e.fake().entrypointIn(sample.phase).rules = nil
			_, err = e.reconcile("named")
			Expect(err).NotTo(HaveOccurred())
			Expect(e.readyOf("named").Reason).To(Equal("Synced"))
			_, own := e.fake().entrypointIn(sample.phase).rule(ref("named"))
			Expect(own).To(BeTrue())
		})
	})
}

func describeRuleKind[O rulesetRuleObject](specs ruleKindSpecs[O]) bool {
	// The kind as its API type names it, which the specs expect refs and
	// objects to carry; one spec checks that the rule kind goes by it too.
	kind := reflect.TypeOf(specs.newObject()).Elem().Name()
	return Describe(kind+" (generated rule kind)", func() {
		const ns = "default"
		ctx := context.Background()
		prefix := strings.ToLower(kind)
		zoneName, accountName, secretName := prefix+"-zone", prefix+"-account", prefix+"-api-token"
		var (
			fake *fakeRulesetAPI
			r    ruleKindReconciler
		)

		// create creates obj and deletes it again after the spec.
		create := func(obj client.Object) {
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
		}

		BeforeEach(func() {
			fake = newFakeRulesetAPI()
			r = specs.newReconciler(k8sClient, func(string) (RulesetRuleAPI, error) { return fake.api(), nil })

			create(&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
				Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
			})
			account := &cloudflarev1alpha1.CloudflareAccount{
				ObjectMeta: metav1.ObjectMeta{Name: accountName},
				Spec: cloudflarev1alpha1.CloudflareAccountSpec{
					AccountID:      "acct-" + prefix,
					TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: secretName, Namespace: ns, Key: "CF_API_TOKEN"},
				},
			}
			create(account)
			account.Status.Conditions = []metav1.Condition{{
				Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Validated", LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, account)).To(Succeed())
			zone := &cloudflarev1alpha1.Zone{
				ObjectMeta: metav1.ObjectMeta{Name: zoneName, Namespace: ns},
				Spec: cloudflarev1alpha1.ZoneSpec{
					AccountRef: corev1.LocalObjectReference{Name: accountName},
					ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{
						Name: prefix + ".example.com",
					},
				},
			}
			create(zone)
			zone.Status.CloudflareMetadata.ZoneID = rulesTestZone
			zone.Status.Conditions = []metav1.Condition{{
				Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
				Reason: "Synced", LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, zone)).To(Succeed())
		})

		key := func(name string) types.NamespacedName { return types.NamespacedName{Name: name, Namespace: ns} }

		// object returns a resource named name, in the Zone's namespace and
		// for it, with the spec a table holds as JSON. An unknown field in the
		// JSON fails the spec: the table must name the API types' fields.
		object := func(name, spec string) O {
			obj := specs.newObject()
			decoder := json.NewDecoder(strings.NewReader(`{"spec":` + spec + `}`))
			decoder.DisallowUnknownFields()
			Expect(decoder.Decode(obj)).To(Succeed(), "the table's spec does not fit the API types")
			obj.SetName(name)
			obj.SetNamespace(ns)
			obj.GetRulesetRuleSpec().ZoneRef.Name = zoneName
			return obj
		}
		// rawObject returns the resource that object returns as JSON, which the
		// API server takes unchanged: an empty value or list that the API types
		// leave out stays in.
		rawObject := func(name, spec string) *unstructured.Unstructured {
			object(name, spec)
			raw := &unstructured.Unstructured{}
			Expect(raw.UnmarshalJSON(fmt.Appendf(nil,
				`{"apiVersion":%q,"kind":%q,"metadata":{"name":%q,"namespace":%q},"spec":%s}`,
				cloudflarev1alpha1.GroupVersion.String(), kind, name, ns, spec))).To(Succeed())
			Expect(unstructured.SetNestedField(raw.Object, zoneName, "spec", "zoneRef", "name")).To(Succeed())
			return raw
		}
		// get reads the resource name.
		get := func(name string) O {
			obj := specs.newObject()
			Expect(k8sClient.Get(ctx, key(name), obj)).To(Succeed())
			return obj
		}
		// createSynced creates a resource named name with spec, carrying the
		// finalizer, and reconciles it once.
		createSynced := func(name, spec string) O {
			obj := object(name, spec)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			create(obj)
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())
			return get(name)
		}
		// replaceSpec replaces the spec of the resource name with spec.
		replaceSpec := func(name, spec string) error {
			current := get(name)
			updated := object(name, spec)
			updated.SetResourceVersion(current.GetResourceVersion())
			updated.SetFinalizers(current.GetFinalizers())
			return k8sClient.Update(ctx, updated)
		}
		// storedRule returns the rule fake Cloudflare holds for the resource
		// name in phase.
		storedRule := func(phase rulesets.Phase, name string) fakeRule {
			rule, ok := fake.entrypointIn(phase).rule(rulesetRuleRef("", kind, ns, name))
			Expect(ok).To(BeTrue(), "Cloudflare has no rule for %s in %s", name, phase)
			return rule
		}
		// holdsRule reports whether fake Cloudflare holds a rule for the
		// resource name in phase, whose entry point may be gone.
		holdsRule := func(phase rulesets.Phase, name string) bool {
			entrypoint, ok := fake.entrypoints[phase]
			if !ok {
				return false
			}
			_, ok = entrypoint.rule(rulesetRuleRef("", kind, ns, name))
			return ok
		}

		It("writes each sample's rule to the phase its spec picks, and reports it in status", func() {
			for i, sample := range specs.samples {
				By(sample.what)
				name := fmt.Sprintf("sample-%d", i)
				obj := createSynced(name, sample.spec)
				Expect(specs.kind.phase(obj)).To(Equal(sample.phase))
				rule := storedRule(sample.phase, name)
				Expect(comparableStoredRule(rule)).To(Equal(comparableJSONRule(sample.rule)))

				ready := meta.FindStatusCondition(obj.GetConditions(), cloudflarev1alpha1.ConditionReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionTrue))
				expectGitOpsHealth(obj, gitopshealth.ArgoCDHealthy, gitopshealth.FluxCurrent)
				Expect(obj.GetRulesetRuleStatus().CloudflareMetadata).To(Equal(cloudflarev1alpha1.RulesetRuleCloudflareMetadata{
					ZoneID:    rulesTestZone,
					RulesetID: fake.entrypointIn(sample.phase).id,
					RuleID:    rule.id(),
					Ref:       rulesetRuleRef("", kind, ns, name),
					Version:   "1",
				}))
			}

			By("keeping each phase's rules apart")
			for i, sample := range specs.samples {
				name := fmt.Sprintf("sample-%d", i)
				Expect(refs(fake.entrypointIn(sample.phase).rules)).To(
					ContainElement(rulesetRuleRef("", kind, ns, name)))
				peers, _, err := r.rules().peers(ctx, rulesTestZone, sample.phase)
				Expect(err).NotTo(HaveOccurred())
				var names []string
				for _, peer := range peers {
					if peer.kind == kind {
						Expect(specs.kind.phase(get(peer.name))).To(Equal(sample.phase))
						names = append(names, peer.name)
					}
				}
				Expect(names).To(ContainElement(name), "the rule is not a peer in its own phase")
			}
		})

		It("writes nothing to Cloudflare once a sample's rule is in sync", func() {
			for i, sample := range specs.samples {
				name := fmt.Sprintf("idle-%d", i)
				createSynced(name, sample.spec)
				writes := fake.writes
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
				Expect(err).NotTo(HaveOccurred())
				Expect(fake.writes).To(Equal(writes), "%s: an idle reconcile wrote to Cloudflare", sample.what)
			}
		})

		It("schedules a drift check after a sync, once the manager sets an interval", func() {
			createSynced("drift-check", specs.samples[0].spec)
			writes := fake.writes
			expectDriftCheck(func() (reconcile.Result, error) {
				return r.Reconcile(ctx, reconcile.Request{NamespacedName: key("drift-check")})
			})
			Expect(fake.writes).To(Equal(writes))
		})

		It("updates the rule in place when the spec changes", func() {
			for i, change := range specs.changes {
				By(change.what)
				name := fmt.Sprintf("change-%d", i)
				sample := specs.samples[change.sample]
				createSynced(name, sample.spec)
				ruleID := storedRule(sample.phase, name).id()
				before := corrections(kind)

				Expect(replaceSpec(name, change.spec)).To(Succeed())
				expectGitOpsHealth(get(name), gitopshealth.ArgoCDProgressing, gitopshealth.FluxInProgress)
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
				Expect(err).NotTo(HaveOccurred())
				expectGitOpsHealth(get(name), gitopshealth.ArgoCDHealthy, gitopshealth.FluxCurrent)
				rule := storedRule(sample.phase, name)
				Expect(rule.id()).To(Equal(ruleID))
				Expect(comparableStoredRule(rule)).To(Equal(comparableJSONRule(change.rule)))
				Expect(get(name).GetRulesetRuleStatus().CloudflareMetadata.Version).To(Equal("2"))
				Expect(corrections(kind)).To(Equal(before), "a changed spec is no drift")

				// The resource goes again, so that a kind with many changes in a
				// phase stays within its quota.
				Expect(k8sClient.Delete(ctx, get(name))).To(Succeed())
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
				Expect(err).NotTo(HaveOccurred())
				Expect(holdsRule(sample.phase, name)).To(BeFalse())
			}
		})

		It("writes a rule changed or deleted outside kflare again, and counts each as a correction", func() {
			sample := specs.samples[0]
			createSynced("drift", sample.spec)
			want := comparableStoredRule(storedRule(sample.phase, "drift"))

			By("changing it")
			storedRule(sample.phase, "drift")["description"] = "changed outside kflare"
			before := corrections(kind)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("drift")})
			Expect(err).NotTo(HaveOccurred())
			Expect(comparableStoredRule(storedRule(sample.phase, "drift"))).To(Equal(want))
			Expect(corrections(kind)).To(Equal(before + 1))

			By("deleting it")
			fake.entrypointIn(sample.phase).rules = nil
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key("drift")})
			Expect(err).NotTo(HaveOccurred())
			Expect(comparableStoredRule(storedRule(sample.phase, "drift"))).To(Equal(want))
			Expect(corrections(kind)).To(Equal(before + 2))

			By("counting nothing once it is back")
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key("drift")})
			Expect(err).NotTo(HaveOccurred())
			Expect(corrections(kind)).To(Equal(before + 2))
		})

		It("deletes the rule with the resource, and keeps it with the retain policy", func() {
			for i, sample := range specs.samples {
				By(sample.what)
				for _, retain := range []bool{false, true} {
					name := fmt.Sprintf("deleted-%d-%t", i, retain)
					obj := createSynced(name, sample.spec)
					if retain {
						obj.SetAnnotations(map[string]string{
							reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain,
						})
						Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					}
					Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
					_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
					Expect(err).NotTo(HaveOccurred())
					Expect(holdsRule(sample.phase, name)).To(Equal(retain))
					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key(name), specs.newObject()))).To(BeTrue())
				}
			}
		})

		// In a phase whose emptied entry point changes what the zone runs
		// (emptiedEntrypointPhases), a deletion that empties the entry point
		// deletes it, unless another resource is about to write to it, and
		// re-triggers the resources that may have lost their rule with it.
		var emptiedSamples []ruleSpecCase
		for _, sample := range specs.samples {
			if emptiedEntrypointPhases[sample.phase] {
				emptiedSamples = append(emptiedSamples, sample)
			}
		}
		if len(emptiedSamples) > 0 {
			reconcileDeleted := func(obj O) {
				GinkgoHelper()
				Expect(k8sClient.Delete(ctx, obj)).To(Succeed())
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(obj)})
				Expect(err).NotTo(HaveOccurred())
			}
			hasEntrypoint := func(phase rulesets.Phase) bool {
				_, ok := fake.entrypoints[phase]
				return ok
			}

			It("deletes the entry point its deletion empties, but not while another resource is to write to it", func() {
				for i, sample := range emptiedSamples {
					By(sample.what)
					reconcileDeleted(createSynced(fmt.Sprintf("emptying-%d", i), sample.spec))
					Expect(hasEntrypoint(sample.phase)).To(BeFalse())

					By("keeping the entry point for a resource not synced yet")
					first, pendingName := createSynced(fmt.Sprintf("first-%d", i), sample.spec), fmt.Sprintf("pending-%d", i)
					pending := object(pendingName, sample.spec)
					pending.SetFinalizers([]string{reconciler.Finalizer})
					create(pending)
					reconcileDeleted(first)
					Expect(hasEntrypoint(sample.phase)).To(BeTrue())
					Expect(fake.entrypointIn(sample.phase).rules).To(BeEmpty())
					_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(pendingName)})
					Expect(err).NotTo(HaveOccurred())
					Expect(holdsRule(sample.phase, pendingName)).To(BeTrue())
					reconcileDeleted(get(pendingName))
				}
			})

			It("re-triggers the resources that may have lost their rule when one is deleted", func() {
				sample := emptiedSamples[0]
				createSynced("synced", sample.spec)
				for _, name := range []string{"pending", "elsewhere"} {
					create(object(name, sample.spec))
				}
				elsewhere := get("elsewhere")
				elsewhere.GetRulesetRuleStatus().CloudflareMetadata.ZoneID = "zone-elsewhere"
				Expect(k8sClient.Status().Update(ctx, elsewhere)).To(Succeed())

				deleted := specs.newObject()
				deleted.SetName("gone")
				deleted.SetNamespace(ns)
				deleted.GetRulesetRuleStatus().CloudflareMetadata.ZoneID = rulesTestZone
				Expect(r.rules().rulesInZoneOfDeleted(ctx, deleted)).To(ConsistOf(
					reconcile.Request{NamespacedName: key("synced")},
					reconcile.Request{NamespacedName: key("pending")},
				))

				By("re-triggering every resource when the deleted one never synced")
				deleted.GetRulesetRuleStatus().CloudflareMetadata.ZoneID = ""
				Expect(r.rules().rulesInZoneOfDeleted(ctx, deleted)).To(HaveLen(3))
				Expect(r.rules().rulesInZoneOfDeleted(ctx, &cloudflarev1alpha1.Zone{})).To(BeEmpty())

				By("watching the deletions of every kind in the phase, each once")
				kinds := specs.kind.deletionsWatched()
				watched := make([]string, 0, len(kinds))
				for _, k := range kinds {
					watched = append(watched, k.name)
				}
				var inPhase []string
				for _, k := range rulesetRuleKinds {
					if slices.Contains(k.phases, sample.phase) {
						inPhase = append(inPhase, k.name)
					}
				}
				Expect(watched).To(ConsistOf(inPhase))
				Expect(watched).To(ContainElement(kind))
			})
		} else {
			It("watches the deletions of no kind, outside a phase whose emptied entry point kflare deletes", func() {
				Expect(specs.kind.deletionsWatched()).To(BeEmpty())
			})
		}

		// reconcilePaused reconciles the resource name, and checks that it made
		// no Cloudflare call and scheduled nothing.
		reconcilePaused := func(name string) {
			GinkgoHelper()
			calls := 0
			fake.before = func(string) { calls++ }
			defer func() { fake.before = nil }()
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())
			Expect(calls).To(BeZero(), "a paused resource called Cloudflare")
		}
		// readyOf returns the Ready condition of the resource name.
		readyOf := func(name string) metav1.Condition {
			GinkgoHelper()
			condition := meta.FindStatusCondition(get(name).GetConditions(), cloudflarev1alpha1.ConditionReady)
			Expect(condition).NotTo(BeNil())
			return *condition
		}

		It("calls Cloudflare for nothing from a namespace its account leaves out, and writes the rule once allowed",
			func() {
				sample := specs.samples[0]
				obj := object("denied", sample.spec)
				obj.SetFinalizers([]string{reconciler.Finalizer})
				create(obj)
				allowOnlyNamespace(ctx, accountName, "some-other-namespace")

				calls := 0
				fake.before = func(string) { calls++ }
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("denied")})
				fake.before = nil
				Expect(err).NotTo(HaveOccurred())
				Expect(calls).To(BeZero(), "a namespace the account leaves out reached Cloudflare")
				Expect(readyOf("denied").Status).To(Equal(metav1.ConditionFalse))
				Expect(readyOf("denied").Reason).To(Equal(reasonAccountNotAllowed))

				By("writing it once the account allows the namespace")
				allowOnlyNamespace(ctx, accountName, ns)
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key("denied")})
				Expect(err).NotTo(HaveOccurred())
				Expect(holdsRule(sample.phase, "denied")).To(BeTrue())
				Expect(readyOf("denied").Reason).To(Equal("Synced"))
			})

		It("deletes the rule of a resource in a namespace its account allows", func() {
			sample := specs.samples[0]
			createSynced("allowed-deleted", sample.spec)
			allowOnlyNamespace(ctx, accountName, ns)
			Expect(k8sClient.Delete(ctx, get("allowed-deleted"))).To(Succeed())
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("allowed-deleted")})
			Expect(err).NotTo(HaveOccurred())
			Expect(holdsRule(sample.phase, "allowed-deleted")).To(BeFalse(),
				"a delete from an allowed namespace left the rule")
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("allowed-deleted"), specs.newObject()))).To(BeTrue())
		})

		It("deletes a rule's resource in a namespace no longer allowed, and leaves the rule", func() {
			sample := specs.samples[0]
			createSynced("denied-deleted", sample.spec)
			allowOnlyNamespace(ctx, accountName, "some-other-namespace")
			Expect(k8sClient.Delete(ctx, get("denied-deleted"))).To(Succeed())

			calls := 0
			fake.before = func(string) { calls++ }
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("denied-deleted")})
			fake.before = nil
			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(BeZero(), "a namespace the account leaves out reached Cloudflare")
			Expect(holdsRule(sample.phase, "denied-deleted")).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("denied-deleted"), specs.newObject()))).To(BeTrue(),
				"the resource kept its finalizer")
		})

		// reconcileOutside reconciles the resource name in an installation of
		// scope, and checks that it made no Cloudflare call.
		reconcileOutside := func(name string, scope WatchScope) {
			GinkgoHelper()
			calls := 0
			fake.before = func(string) { calls++ }
			defer func() { fake.before = nil }()
			_, err := r.Reconcile(WithWatchScope(ctx, scope), reconcile.Request{NamespacedName: key(name)})
			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(BeZero(), "a resource outside its installation's scope reached Cloudflare")
		}
		// moveToken points the CloudflareAccount's token at a Secret in
		// namespace, of the same name.
		moveToken := func(namespace string) {
			GinkgoHelper()
			account := &cloudflarev1alpha1.CloudflareAccount{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: accountName}, account)).To(Succeed())
			account.Spec.TokenSecretRef.Namespace = namespace
			Expect(k8sClient.Update(ctx, account)).To(Succeed())
		}
		// labelZone gives the Zone labels.
		labelZone := func(labels map[string]string) {
			GinkgoHelper()
			zone := &cloudflarev1alpha1.Zone{}
			Expect(k8sClient.Get(ctx, key(zoneName), zone)).To(Succeed())
			zone.Labels = labels
			Expect(k8sClient.Update(ctx, zone)).To(Succeed())
		}
		watching := func() WatchScope { return mustWatchScope(ns, "", k8sClient) }
		selecting := func() WatchScope { return mustWatchScope("", instanceLabel+"=a", k8sClient) }

		It("calls Cloudflare for nothing while its account's token is in a namespace its installation does not "+
			"watch, and writes the rule once it is in one", func() {
			sample := specs.samples[0]
			obj := object("unwatched", sample.spec)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			create(obj)
			moveToken("scope-elsewhere")
			reconcileOutside("unwatched", watching())
			Expect(readyOf("unwatched").Status).To(Equal(metav1.ConditionFalse))
			Expect(readyOf("unwatched").Reason).To(Equal(reasonNotWatched))
			Expect(readyOf("unwatched").Message).To(ContainSubstring(
				`its token Secret is in namespace "scope-elsewhere", which this installation does not watch`))

			By("writing it once the token is back in a namespace it watches")
			moveToken(ns)
			_, err := r.Reconcile(WithWatchScope(ctx, watching()), reconcile.Request{NamespacedName: key("unwatched")})
			Expect(err).NotTo(HaveOccurred())
			Expect(holdsRule(sample.phase, "unwatched")).To(BeTrue())
			Expect(readyOf("unwatched").Reason).To(Equal("Synced"))
		})

		It("calls Cloudflare for nothing while its Zone is outside its installation's selector", func() {
			sample := specs.samples[0]
			obj := object("unselected", sample.spec)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			create(obj)
			reconcileOutside("unselected", selecting())
			Expect(readyOf("unselected").Reason).To(Equal(reasonNotWatched))
			Expect(readyOf("unselected").Message).To(Equal(fmt.Sprintf(`Zone %q is outside what this kflare `+
				`installation watches: its labels do not match this installation's selector kflare.dev/instance=a`,
				zoneName)))
			Expect(holdsRule(sample.phase, "unselected")).To(BeFalse())
		})

		It("deletes a rule's resource whose account left its installation's scope, and leaves the rule, with a "+
			"Warning Event", func() {
			recorder := events.NewFakeRecorder(10)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			sample := specs.samples[0]
			createSynced("unwatched-deleted", sample.spec)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}
			moveToken("scope-elsewhere")
			Expect(k8sClient.Delete(ctx, get("unwatched-deleted"))).To(Succeed())
			reconcileOutside("unwatched-deleted", watching())
			Expect(holdsRule(sample.phase, "unwatched-deleted")).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("unwatched-deleted"), specs.newObject()))).To(BeTrue(),
				"the resource kept its finalizer")
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonNotWatched),
				ContainSubstring("stays in Cloudflare"))))
		})

		It("deletes a rule's resource whose Zone left its installation's selector, and leaves the rule", func() {
			sample := specs.samples[0]
			createSynced("unselected-deleted", sample.spec)
			// The account is inside the scope: only the Zone keeps the rule.
			account := &cloudflarev1alpha1.CloudflareAccount{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: accountName}, account)).To(Succeed())
			account.Labels = map[string]string{instanceLabel: "a"}
			Expect(k8sClient.Update(ctx, account)).To(Succeed())
			labelZone(map[string]string{instanceLabel: "b"})
			Expect(k8sClient.Delete(ctx, get("unselected-deleted"))).To(Succeed())
			reconcileOutside("unselected-deleted", selecting())
			Expect(holdsRule(sample.phase, "unselected-deleted")).To(BeTrue())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("unselected-deleted"), specs.newObject()))).To(BeTrue(),
				"the resource kept its finalizer")
		})

		// reconcileHeld reconciles the resource name, and checks that it made
		// no Cloudflare call and comes back later.
		reconcileHeld := func(name string) {
			GinkgoHelper()
			calls := 0
			fake.before = func(string) { calls++ }
			defer func() { fake.before = nil }()
			result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(calls).To(BeZero(), "a reconcile held by a rate limit called Cloudflare")
		}

		It("keeps a Ready rule Ready while held", func() {
			createSynced("held", specs.samples[0].spec)
			holdToken(ctx, key(secretName))
			reconcileHeld("held")
			Expect(readyOf("held").Status).To(Equal(metav1.ConditionTrue))
			Expect(readyOf("held").Reason).To(Equal("Synced"))
		})

		It("reports a rule not in sync yet as RateLimited, then writes it", func() {
			sample := specs.samples[0]
			obj := object("held-new", sample.spec)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			create(obj)
			holdToken(ctx, key(secretName))
			reconcileHeld("held-new")
			Expect(readyOf("held-new").Status).To(Equal(metav1.ConditionFalse))
			Expect(readyOf("held-new").Reason).To(Equal(reasonRateLimited))

			By("writing it once the limit lifts")
			releaseToken(ctx, key(secretName))
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("held-new")})
			Expect(err).NotTo(HaveOccurred())
			Expect(holdsRule(sample.phase, "held-new")).To(BeTrue())
			Expect(readyOf("held-new").Reason).To(Equal("Synced"))
		})

		It("keeps a rule and its finalizer while held, and deletes both afterwards", func() {
			sample := specs.samples[0]
			createSynced("held-deleted", sample.spec)
			holdToken(ctx, key(secretName))
			Expect(k8sClient.Delete(ctx, get("held-deleted"))).To(Succeed())
			reconcileHeld("held-deleted")
			Expect(holdsRule(sample.phase, "held-deleted")).To(BeTrue())
			Expect(get("held-deleted").GetFinalizers()).To(ContainElement(reconciler.Finalizer))

			By("deleting both once the limit lifts")
			releaseToken(ctx, key(secretName))
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("held-deleted")})
			Expect(err).NotTo(HaveOccurred())
			Expect(holdsRule(sample.phase, "held-deleted")).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("held-deleted"), specs.newObject()))).To(BeTrue())
		})

		It("calls Cloudflare for nothing while paused, and writes the changed rule once unpaused", func() {
			sample, spec, rule := specs.samples[0], specs.samples[0].spec, specs.samples[0].rule
			if len(specs.changes) > 0 {
				change := specs.changes[0]
				sample, spec, rule = specs.samples[change.sample], change.spec, change.rule
			}
			createSynced("paused", sample.spec)
			observed := readyOf("paused").ObservedGeneration
			Expect(replaceSpec("paused", spec)).To(Succeed())
			setPaused(ctx, get("paused"), true)
			reconcilePaused("paused")
			Expect(readyOf("paused").Status).To(Equal(metav1.ConditionTrue))
			Expect(readyOf("paused").Reason).To(Equal(reasonPaused))
			Expect(readyOf("paused").ObservedGeneration).To(Equal(observed), "the spec changed while paused is not observed")
			Expect(comparableStoredRule(storedRule(sample.phase, "paused"))).To(Equal(comparableJSONRule(sample.rule)),
				"the rule is as the last sync left it")

			By("writing the changed rule once unpaused")
			setPaused(ctx, get("paused"), false)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("paused")})
			Expect(err).NotTo(HaveOccurred())
			Expect(comparableStoredRule(storedRule(sample.phase, "paused"))).To(Equal(comparableJSONRule(rule)))
			Expect(readyOf("paused").Reason).To(Equal("Synced"))
		})

		It("keeps a paused resource's rule and finalizer when it is deleted, and deletes both once unpaused", func() {
			sample := specs.samples[0]
			createSynced("paused-deleted", sample.spec)
			setPaused(ctx, get("paused-deleted"), true)
			Expect(k8sClient.Delete(ctx, get("paused-deleted"))).To(Succeed())
			reconcilePaused("paused-deleted")
			Expect(holdsRule(sample.phase, "paused-deleted")).To(BeTrue())
			Expect(get("paused-deleted").GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(readyOf("paused-deleted").Reason).To(Equal(reasonPaused))
			Expect(readyOf("paused-deleted").Message).To(Equal(pausedDeletionMessage))

			By("deleting both once unpaused")
			setPaused(ctx, get("paused-deleted"), false)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("paused-deleted")})
			Expect(err).NotTo(HaveOccurred())
			Expect(holdsRule(sample.phase, "paused-deleted")).To(BeFalse())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key("paused-deleted"), specs.newObject()))).To(BeTrue())
		})

		describeRuleObserve(ruleSpecEnv[O]{
			specs: specs, ctx: ctx, kind: kind, ns: ns,
			fake: func() *fakeRulesetAPI { return fake },
			reconcile: func(name string) (ctrl.Result, error) {
				return r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
			},
			peers: func(phase rulesets.Phase) ([]rulesetRulePeer, map[string]bool, error) {
				return r.rules().peers(ctx, rulesTestZone, phase)
			},
			object: object, get: get, create: create, createSynced: createSynced, readyOf: readyOf,
		})

		It("adds no finalizer to a resource created paused", func() {
			obj := object("created-paused", specs.samples[0].spec)
			obj.SetAnnotations(map[string]string{reconciler.PausedAnnotation: "true"})
			create(obj)
			reconcilePaused("created-paused")
			Expect(get("created-paused").GetFinalizers()).To(BeEmpty())
			Expect(readyOf("created-paused").Status).To(Equal(metav1.ConditionUnknown))
			Expect(readyOf("created-paused").Reason).To(Equal(reasonPaused))
		})

		It("keeps zoneRef and the type immutable", func() {
			obj := object("immutable", specs.samples[0].spec)
			create(obj)
			obj.GetRulesetRuleSpec().ZoneRef.Name = "another-zone"
			Expect(k8sClient.Update(ctx, obj)).To(MatchError(ContainSubstring("zoneRef is immutable")))
			for _, retype := range specs.retypes {
				By(retype.what)
				Expect(replaceSpec("immutable", retype.spec)).To(MatchError(ContainSubstring(retype.message)))
			}
		})

		It("makes its Zone wait for it before the Zone is deleted, and releases the Zone once it is gone", func() {
			create(object("dependent", specs.samples[0].spec))
			dependents, err := dependentsOf(ctx, k8sClient, ns, zoneName, zoneDependents)
			Expect(err).NotTo(HaveOccurred())
			Expect(dependents).To(ContainElement(kind + " " + ns + "/dependent"))

			By("running the Zone controller, which must hear of the " + kind + "'s deletion")
			mgr, err := manager.New(cfg, manager.Options{
				Controller: config.Controller{SkipNameValidation: new(true)},
				Metrics:    metricsserver.Options{BindAddress: "0"},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect((&ZoneReconciler{
				Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
				NewZoneAPI: func(string) (ZoneAPI, error) { return nil, errors.New("this spec calls no Cloudflare API") },
			}).SetupWithManager(mgr)).To(Succeed())
			mgrCtx, stop := context.WithCancel(ctx)
			stopped := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(stopped)
				Expect(mgr.Start(mgrCtx)).To(Succeed())
			}()
			// Stop it before the next spec, which may reconcile Zones itself.
			DeferCleanup(func() {
				stop()
				Eventually(stopped).Should(BeClosed())
			})

			By("deleting the Zone, retained, which waits for the " + kind)
			zone := &cloudflarev1alpha1.Zone{}
			Expect(k8sClient.Get(ctx, key(zoneName), zone)).To(Succeed())
			patch := client.MergeFrom(zone.DeepCopy())
			zone.Finalizers = append(zone.Finalizers, reconciler.Finalizer)
			zone.Annotations = map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain}
			Expect(k8sClient.Patch(ctx, zone, patch)).To(Succeed())
			Expect(k8sClient.Delete(ctx, zone)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8sClient.Get(ctx, key(zoneName), zone)).To(Succeed())
				ready := meta.FindStatusCondition(zone.Status.Conditions, cloudflarev1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Reason).To(Equal("InUse"))
			}).WithTimeout(10 * time.Second).Should(Succeed())

			By("deleting the " + kind + ", which releases the Zone")
			Expect(k8sClient.Delete(ctx, get("dependent"))).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, key(zoneName), &cloudflarev1alpha1.Zone{}))
			}).WithTimeout(10*time.Second).Should(BeTrue(), "the Zone was not re-triggered by the %s's deletion", kind)
		})

		It("converts specs that set every field into the rules they ask for", func() {
			Expect(specs.full).NotTo(BeEmpty())
			for i, full := range specs.full {
				By(full.what)
				rule := specs.kind.definition(object(fmt.Sprintf("full-%d", i), full.spec))
				Expect(comparableStoredRule(sent(rule))).To(Equal(comparableJSONRule(full.rule)))
			}
		})

		It("reports each conflict Cloudflare refuses its rule with, and writes the rule once it is gone", func() {
			Expect(specs.kind.conflicts).To(Equal(specs.conflicts), "the kind's conflicts are not its entry's")
			sample := specs.samples[0]
			for _, code := range slices.Sorted(maps.Keys(specs.conflicts)) {
				reason := specs.conflicts[code]
				By(reason)
				name := fmt.Sprintf("conflict-%d", code)
				refusal := v7APIError(http.MethodPost, "zones/"+rulesTestZone+"/rulesets", http.StatusBadRequest, code,
					"refused by the fake")
				fake.errs["Rulesets.New"], fake.errs["Rules.New"] = refusal, refusal
				obj := object(name, sample.spec)
				obj.SetFinalizers([]string{reconciler.Finalizer})
				create(obj)
				result, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
				ready := meta.FindStatusCondition(get(name).GetConditions(), cloudflarev1alpha1.ConditionReady)
				Expect(ready).NotTo(BeNil())
				Expect(ready.Status).To(Equal(metav1.ConditionFalse))
				Expect(ready.Reason).To(Equal(reason))
				Expect(ready.Message).To(Equal(fmt.Sprintf("Cloudflare refused the rule: refused by the fake (%d)", code)))
				Expect(holdsRule(sample.phase, name)).To(BeFalse())
				expectGitOpsHealth(get(name), gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)

				By("writing the rule once the conflict is gone")
				delete(fake.errs, "Rulesets.New")
				delete(fake.errs, "Rules.New")
				_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: key(name)})
				Expect(err).NotTo(HaveOccurred())
				Expect(holdsRule(sample.phase, name)).To(BeTrue())
			}
		})

		It("is Degraded in Argo CD and Failed in Flux when Cloudflare refuses its rule", func() {
			refusal := v7APIError(http.MethodPost, "zones/"+rulesTestZone+"/rulesets", http.StatusBadRequest, 1,
				"refused by the fake")
			fake.errs["Rulesets.New"], fake.errs["Rules.New"] = refusal, refusal
			obj := object("refused", specs.samples[0].spec)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			create(obj)
			_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key("refused")})
			Expect(err).NotTo(HaveOccurred())
			Expect(meta.FindStatusCondition(get("refused").GetConditions(), cloudflarev1alpha1.ConditionReady).Reason).
				To(Equal("TerminalError"))
			expectGitOpsHealth(get("refused"), gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)
		})

		It("refuses the specs its validation does not allow", func() {
			for i, invalid := range specs.invalid {
				By(invalid.what)
				err := k8sClient.Create(ctx, rawObject(fmt.Sprintf("invalid-%d", i), invalid.spec))
				Expect(err).To(MatchError(ContainSubstring(invalid.message)))
			}
		})

		It("registers with a manager, and falls back to the production client", func() {
			mgr, err := manager.New(cfg, manager.Options{
				Controller: config.Controller{SkipNameValidation: new(true)},
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(specs.newReconciler(mgr.GetClient(), nil).SetupWithManager(mgr)).To(Succeed())
			_, err = specs.newReconciler(k8sClient, nil).rules().newAPI("")
			Expect(err).To(HaveOccurred(), "the production client rejects an empty token")
		})

		It("is named after its API type, which its rules' refs are derived from", func() {
			gvk, err := apiutil.GVKForObject(specs.newObject(), k8sClient.Scheme())
			Expect(err).NotTo(HaveOccurred())
			Expect(gvk.Kind).To(Equal(kind))
			Expect(specs.kind.name).To(Equal(kind), "another name would change the ref of every rule the kind manages")
		})
	})
}
