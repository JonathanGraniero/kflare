/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/zones"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// fakeZoneAccount is the account the shared specs' Zones use, which
// crudSpecEnv names after the kind: a zone's calls name no account.
const fakeZoneAccount = "acct-gen-zone"

// cloudflareZone is a zone as Cloudflare answers with it. zone reads it from
// its JSON, as v7 does, so that the zone's raw JSON holds the plan change
// pending, which v7's zones.Zone has no field for.
type cloudflareZone struct {
	id, name, zoneType, status, account string
	nameServers                         []string
	plan, pending                       string
	subscribed                          bool
}

func (z cloudflareZone) zone() zones.Zone {
	GinkgoHelper()
	body := map[string]any{"id": z.id, "name": z.name, "type": z.zoneType, "status": z.status,
		"account": map[string]string{"id": z.account}, "name_servers": z.nameServers,
		"plan": map[string]any{"legacy_id": z.plan, "is_subscribed": z.subscribed}}
	if z.pending != "" {
		body["plan_pending"] = map[string]string{"legacy_id": z.pending}
	}
	data, err := json.Marshal(body)
	Expect(err).NotTo(HaveOccurred())
	var zone zones.Zone
	Expect(json.Unmarshal(data, &zone)).To(Succeed())
	return zone
}

// cloudflareZoneOf is zone's cloudflareZone, for a fake to change.
func cloudflareZoneOf(zone *zones.Zone) cloudflareZone {
	plans := zonePlansOf(zone)
	return cloudflareZone{id: zone.ID, name: zone.Name, zoneType: string(zone.Type), status: string(zone.Status),
		account: zone.Account.ID, nameServers: zone.NameServers, plan: plans.Plan.LegacyID,
		subscribed: plans.Plan.IsSubscribed, pending: plans.Pending.LegacyID}
}

// fakeZonePlans holds what a store's fake keeps across reconciles: the rate plan
// sent as a new subscription or a change of one, the error to answer with, and
// the plan a zone reports once it has changed.
type fakeZonePlans struct {
	// calls counts the changes of plan, whatever they were sent.
	calls            int
	created, updated string
	err, rereadErr   error
	after, pending   string
	afterSubscribed  bool
	// allAccounts makes the list answer the zones of every account the
	// token reaches, as if Cloudflare left its account filter out.
	allAccounts bool
}

// fakeZoneAPI is an in-memory zones.ZoneService on a fakeCRUDStore.
type fakeZoneAPI struct {
	*fakeCRUDStore[zones.Zone]
	account string
}

var _ ZoneAPI = fakeZoneAPI{}

func newFakeZoneAPI(store *fakeCRUDStore[zones.Zone], account string) fakeZoneAPI {
	if store.extra == nil {
		store.extra = &fakeZonePlans{}
	}
	return fakeZoneAPI{store, account}
}

func (f fakeZoneAPI) plans() *fakeZonePlans { return f.extra.(*fakeZonePlans) }

func (f fakeZoneAPI) New(_ context.Context, params zones.ZoneNewParams, _ ...option.RequestOption) (*zones.Zone,
	error) {
	f.sent = append(f.sent, params)
	accountID := params.Account.Value.ID.Value
	return f.create(accountID, "", "", func(id string) zones.Zone {
		return cloudflareZone{id: id, name: params.Name.Value, zoneType: string(params.Type.Value),
			account: accountID, status: "pending", nameServers: []string{"a.ns.cloudflare.com"},
			plan: "free"}.zone()
	})
}

func (f fakeZoneAPI) Get(_ context.Context, params zones.ZoneGetParams, _ ...option.RequestOption) (*zones.Zone,
	error) {
	if plans := f.plans(); plans.rereadErr != nil && (plans.created != "" || plans.updated != "") {
		return nil, plans.rereadErr
	}
	return f.get(f.account, "", params.ZoneID.Value)
}

// List answers the zones with the name, of the account, as Cloudflare does: a
// name and an account hold one zone at most, so the list is one page.
func (f fakeZoneAPI) List(_ context.Context, params zones.ZoneListParams,
	_ ...option.RequestOption) (*pagination.V4PagePaginationArray[zones.Zone], error) {
	accountID := params.Account.Value.ID.Value
	all, err := fakeListAll(f.fakeCRUDStore, accountID, "", func(current *zones.Zone) zones.Zone { return *current })
	if err != nil {
		return nil, err
	}
	page := &pagination.V4PagePaginationArray[zones.Zone]{}
	for _, zone := range all.Result {
		if zone.Name == params.Name.Value && (zone.Account.ID == accountID || f.plans().allAccounts) {
			page.Result = append(page.Result, zone)
		}
	}
	return page, nil
}

func (f fakeZoneAPI) Edit(_ context.Context, params zones.ZoneEditParams, _ ...option.RequestOption) (*zones.Zone,
	error) {
	return f.update(f.account, "", params.ZoneID.Value, func(current *zones.Zone) {
		edited := cloudflareZoneOf(current)
		edited.zoneType = string(params.Type.Value)
		*current = edited.zone()
	})
}

func (f fakeZoneAPI) Delete(_ context.Context, params zones.ZoneDeleteParams,
	_ ...option.RequestOption) (*zones.ZoneDeleteResponse, error) {
	if err := f.delete(f.account, "", params.ZoneID.Value); err != nil {
		return nil, err
	}
	return &zones.ZoneDeleteResponse{ID: params.ZoneID.Value}, nil
}

func (f fakeZoneAPI) SetPlan(_ context.Context, id, ratePlan string, subscribed bool) error {
	plans := f.plans()
	plans.calls++
	if plans.err != nil {
		return plans.err
	}
	if subscribed {
		plans.updated = ratePlan
	} else {
		plans.created = ratePlan
	}
	changed := f.objects[id]
	zone := cloudflareZoneOf(&changed)
	zone.plan, zone.subscribed, zone.pending = plans.after, plans.afterSubscribed, plans.pending
	f.objects[id] = zone.zone()
	return nil
}

var _ = describeCRUDKind(crudKindSpecs[*cloudflarev1alpha1.Zone, ZoneAPI, zoneObject, zoneListed]{
	kind:           zoneKind,
	keyField:       "name",
	claimLabel:     "kflare.dev/zone-id",
	conflictReason: reasonNameConflict,
	newReconciler: func(c client.Client,
		newAPI func(string) (ZoneAPI, error)) crudKindReconciler[*cloudflarev1alpha1.Zone, ZoneAPI, zoneObject, zoneListed] {
		return &ZoneReconciler{Client: c, Scheme: c.Scheme(), NewZoneAPI: newAPI}
	},
	newFake:    func(store *fakeCRUDStore[zones.Zone]) ZoneAPI { return newFakeZoneAPI(store, fakeZoneAccount) },
	defaultAPI: defaultZoneAPI,
	service:    &zoneService{},
	newResource: func(key types.NamespacedName, parent string) *cloudflarev1alpha1.Zone {
		return &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef:     corev1.LocalObjectReference{Name: parent},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "example.com"},
			},
		}
	},
	seed: func(id, key string, _ map[string]string) zones.Zone {
		return cloudflareZone{id: id, name: key, zoneType: "full", account: fakeZoneAccount}.zone()
	},
	created: func(obj *cloudflarev1alpha1.Zone, _ map[string]string, current *zones.Zone) bool {
		return current.Name == obj.Spec.Name && string(current.Type) == obj.Spec.Type
	},
	// jump_start goes as a request option, which the httptest specs below check.
	sent: func(obj *cloudflarev1alpha1.Zone, _ map[string]string, sent any) bool {
		params := sent.(zones.ZoneNewParams)
		return params.Name.Value == obj.Spec.Name && string(params.Type.Value) == obj.Spec.Type &&
			params.Account.Value.ID.Value == fakeZoneAccount
	},
	observed: func(obj *cloudflarev1alpha1.Zone, current *zones.Zone) bool {
		metadata := obj.Status.CloudflareMetadata
		return metadata.ZoneID == current.ID && metadata.Status == string(current.Status) &&
			len(metadata.NameServers) == len(current.NameServers) &&
			metadata.Plan == zonePlansOf(current).Plan.LegacyID
	},
	defaulted: func(obj *cloudflarev1alpha1.Zone) bool { return obj.Spec.Type == "full" },
	changes: []crudSpecEdit[*cloudflarev1alpha1.Zone]{
		{field: "type", what: "changing type", edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.Type = "partial" }},
	},
	immutable: []crudSpecEdit[*cloudflarev1alpha1.Zone]{
		{field: "accountRef", what: "changing accountRef",
			edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.AccountRef.Name = "other-account" }},
		{field: "name", what: "changing name",
			edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.Name = "example.org" }},
	},
	invalid: []crudSpecEdit[*cloudflarev1alpha1.Zone]{
		{field: "name", what: "a name without a dot",
			edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.Name = "example" }},
		{field: "plan", what: "a plan outside its enum",
			edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.Plan = "platinum" }},
		{field: "type", what: "a type outside its enum",
			edit: func(obj *cloudflarev1alpha1.Zone) { obj.Spec.Type = "secondary" }},
	},
})

var _ = Describe("Zone hooks", func() {
	const (
		ns          = "default"
		accountName = "zone-hooks-account"
		secretName  = "zone-hooks-token"
		accountID   = "zone-hooks-account-id"
	)
	ctx := context.Background()
	key := types.NamespacedName{Name: "site", Namespace: ns}
	var store *fakeCRUDStore[zones.Zone]
	var plans *fakeZonePlans
	var r *ZoneReconciler

	create := func(obj client.Object) {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
	}
	createZone := func(plan string, annotations map[string]string) {
		create(&cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns, Annotations: annotations,
				Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef:     corev1.LocalObjectReference{Name: accountName},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "example.com", Plan: plan},
			},
		})
	}
	getZone := func() *cloudflarev1alpha1.Zone {
		zone := &cloudflarev1alpha1.Zone{}
		Expect(k8sClient.Get(ctx, key, zone)).To(Succeed())
		return zone
	}
	condition := func() metav1.Condition {
		cond := meta.FindStatusCondition(getZone().Status.Conditions, cloudflarev1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil(), "no Ready condition")
		return *cond
	}
	reconcileZone := func() (ctrl.Result, error) {
		return r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	}
	// onPlan stores the account's zone on plan, subscribed or not.
	onPlan := func(plan string, subscribed bool) {
		store.objects["zone-1"] = cloudflareZone{id: "zone-1", name: "example.com", zoneType: "full",
			account: accountID, plan: plan, subscribed: subscribed}.zone()
	}
	// schedule records a plan change Cloudflare has scheduled for the zone.
	schedule := func(plan string) {
		current := store.objects["zone-1"]
		zone := cloudflareZoneOf(&current)
		zone.pending = plan
		store.objects["zone-1"] = zone.zone()
	}
	adopted := map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt}

	BeforeEach(func() {
		store = newFakeCRUDStore[zones.Zone](0, "")
		api := newFakeZoneAPI(store, accountID)
		plans = api.plans()
		r = &ZoneReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			NewZoneAPI: func(string) (ZoneAPI, error) { return api, nil }}
		create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
			Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
		})
		account := &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID:      accountID,
				TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: secretName, Namespace: ns, Key: "CF_API_TOKEN"},
			},
		}
		create(account)
		account.Status.Conditions = []metav1.Condition{{
			Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Validated", LastTransitionTime: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(ctx, account)).To(Succeed())
	})

	It("creates a zone rather than adopt one of another account the token reaches, whatever the list answers",
		func() {
			plans.allAccounts = true
			store.objects["elsewhere"] = cloudflareZone{id: "elsewhere", name: "example.com", zoneType: "full",
				account: "another-account"}.zone()
			createZone("", map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdoptOrCreate})
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(getZone().Status.CloudflareMetadata.ZoneID).NotTo(Equal("elsewhere"))
			Expect(getZone().Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			Expect(store.objects).To(HaveLen(2))
		})

	It("lets a second Zone adopt the zone another Zone manages, and keeps it for the first", func() {
		onPlan("free", false)
		createZone("", adopted)
		_, err := reconcileZone()
		Expect(err).NotTo(HaveOccurred())
		Expect(condition().Reason).To(Equal("Synced"))
		Expect(getZone().Labels).To(HaveKeyWithValue(cloudflarev1alpha1.ZoneIDLabel, "zone-1"))

		other := types.NamespacedName{Name: "site", Namespace: "kube-public"}
		create(&cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: other.Name, Namespace: other.Namespace, Annotations: adopted,
				Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef:     corev1.LocalObjectReference{Name: accountName},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "example.com"},
			},
		})
		_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: other})
		Expect(err).NotTo(HaveOccurred())
		second := &cloudflarev1alpha1.Zone{}
		Expect(k8sClient.Get(ctx, other, second)).To(Succeed())
		Expect(second.Status.CloudflareMetadata.ZoneID).To(Equal("zone-1"))
		cond := meta.FindStatusCondition(second.Status.Conditions, cloudflarev1alpha1.ConditionReady)
		Expect(cond.Reason).To(Equal("Synced"))
	})

	Describe("the plan", func() {
		It("leaves the plan alone when spec.plan is unset", func() {
			onPlan("pro", true)
			createZone("", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.calls).To(BeZero())
			Expect(getZone().Status.CloudflareMetadata.Plan).To(Equal("pro"))
		})

		It("leaves a change Cloudflare has scheduled alone when spec.plan is unset", func() {
			onPlan("business", true)
			schedule("pro")
			createZone("", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.calls).To(BeZero())
			Expect(getZone().Status.CloudflareMetadata.PendingPlan).To(Equal("pro"))
		})

		It("does nothing when the zone is already on the plan", func() {
			onPlan("pro", true)
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.calls).To(BeZero())
		})

		It("creates a subscription to upgrade a free zone", func() {
			onPlan("free", false)
			plans.after, plans.afterSubscribed = "pro", true
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.created).To(Equal("CF_PRO"))
			Expect(plans.updated).To(BeEmpty())
			Expect(getZone().Status.CloudflareMetadata.Plan).To(Equal("pro"), "status shows the new plan")
			Expect(condition().Reason).To(Equal("Synced"))
		})

		It("counts putting a zone back on its plan, after someone changed it, as a correction", func() {
			onPlan("pro", true)
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.calls).To(BeZero())
			Expect(condition().Reason).To(Equal("Synced"))

			onPlan("free", false)
			plans.after, plans.afterSubscribed = "pro", true
			before := corrections("Zone")
			_, err = reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.created).To(Equal("CF_PRO"))
			Expect(corrections("Zone")).To(Equal(before + 1))
		})

		It("updates the subscription of a paid zone and reports a scheduled downgrade", func() {
			onPlan("business", true)
			plans.after, plans.afterSubscribed = "business", true
			plans.pending = "pro"
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.updated).To(Equal("CF_PRO"))
			Expect(plans.created).To(BeEmpty())
			metadata := getZone().Status.CloudflareMetadata
			Expect(metadata.Plan).To(Equal("business"))
			Expect(metadata.PendingPlan).To(Equal("pro"))
		})

		It("does not change the plan again while the change is pending", func() {
			onPlan("business", true)
			schedule("pro")
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(plans.calls).To(BeZero())
		})

		It("sets TerminalError when Cloudflare refuses the plan change", func() {
			onPlan("free", false)
			plans.err = v7APIError(http.MethodPost, "subscription", http.StatusForbidden, 1000, "no payment method")
			createZone("pro", adopted)
			result, err := reconcileZone()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue())
			Expect(condition().Reason).To(Equal("TerminalError"))
			Expect(getZone().Status.CloudflareMetadata.ZoneID).To(Equal("zone-1"), "status keeps the zone")
		})

		It("returns a failed read of the zone after a plan change for back-off", func() {
			onPlan("free", false)
			plans.rereadErr = errors.New("unavailable")
			createZone("pro", adopted)
			_, err := reconcileZone()
			Expect(err).To(MatchError("unavailable"))
		})
	})

	It("sends full for an unset type, in memory too", func() {
		Expect(desiredZoneType(&cloudflarev1alpha1.Zone{})).To(Equal("full"))
	})
})

// The calls a Zone makes, as cloudflare-go v7 sends them to a stand-in for
// Cloudflare: what the fake above cannot see, as the test account cannot
// create a zone or change a plan.
var _ = Describe("Zone's calls to Cloudflare", func() {
	type request struct{ method, uri, body string }
	ctx := context.Background()
	var requests []request

	// serve returns a zoneService whose calls the stand-in records, each
	// answered with result.
	serve := func(result string) ZoneAPI {
		requests = nil
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			requests = append(requests, request{r.Method, r.URL.RequestURI(), string(body)})
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":`+result+`}`)
		}))
		DeferCleanup(server.Close)
		client, err := cfpkg.New("token")
		Expect(err).NotTo(HaveOccurred())
		return &zoneService{ZoneService: zones.NewZoneService(
			append(client.V7Options(), option.WithBaseURL(server.URL+"/"))...)}
	}
	zone := func(zoneType string) *cloudflarev1alpha1.Zone {
		return &cloudflarev1alpha1.Zone{Spec: cloudflarev1alpha1.ZoneSpec{
			ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "example.com", Type: zoneType}}}
	}

	It("creates a zone in the account, of its type, and asks Cloudflare to scan its DNS records", func() {
		api := serve(`{"id":"zone-1","name":"example.com","type":"partial","account":{"id":"acct"}}`)
		created, err := zoneKind.create(ctx, api, "acct", zone("partial"), nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(created.ID).To(Equal("zone-1"))
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].method + " " + requests[0].uri).To(Equal("POST /zones"))
		Expect(requests[0].body).To(MatchJSON(
			`{"account":{"id":"acct"},"name":"example.com","type":"partial","jump_start":true}`))
	})

	It("lists the account's zones with the name", func() {
		api := serve(`[{"id":"zone-1","name":"example.com","account":{"id":"acct"}}]`)
		page, err := zoneKind.listAll(ctx, api, zone("full"), "acct")
		Expect(err).NotTo(HaveOccurred())
		Expect(page.Result).To(HaveLen(1))
		Expect(requests).To(HaveLen(1))
		Expect(requests[0].method + " " + requests[0].uri).To(Equal("GET /zones?account.id=acct&name=example.com"))
	})

	It("reports the plan change Cloudflare has scheduled", func() {
		api := serve(`{"id":"zone-1","name":"example.com","type":"full","account":{"id":"acct"},` +
			`"plan":{"legacy_id":"business","is_subscribed":true},"plan_pending":{"legacy_id":"pro"}}`)
		obj := zone("full")
		current, err := zoneKind.get(ctx, api, obj, "acct", "zone-1")
		Expect(err).NotTo(HaveOccurred())
		Expect(requests[0].method + " " + requests[0].uri).To(Equal("GET /zones/zone-1"))
		observeZone(obj, current)
		Expect(obj.Status.CloudflareMetadata.Plan).To(Equal("business"))
		Expect(obj.Status.CloudflareMetadata.PendingPlan).To(Equal("pro"))
		obj.Spec.Plan = "pro"
		Expect(zoneDifferences(obj, current, nil)).To(BeEmpty(), "the change is under way")
	})

	It("creates a subscription for a zone that has none, and changes a paid zone's", func() {
		api := serve(`{}`)
		Expect(api.SetPlan(ctx, "zone-1", "CF_PRO", false)).To(Succeed())
		Expect(api.SetPlan(ctx, "zone-1", "CF_BIZ", true)).To(Succeed())
		Expect(requests).To(HaveLen(2))
		Expect(requests[0].method + " " + requests[0].uri).To(Equal("POST /zones/zone-1/subscription"))
		Expect(requests[0].body).To(MatchJSON(`{"rate_plan":{"id":"CF_PRO"}}`))
		Expect(requests[1].method + " " + requests[1].uri).To(Equal("PUT /zones/zone-1/subscription"))
		Expect(requests[1].body).To(MatchJSON(`{"rate_plan":{"id":"CF_BIZ"}}`))
	})

	It("changes a zone's type, and deletes a zone", func() {
		api := serve(`{"id":"zone-1"}`)
		_, err := zoneKind.update(ctx, api, zone("partial"), "acct", "zone-1", nil)
		Expect(err).NotTo(HaveOccurred())
		Expect(zoneKind.delete(ctx, api, zone("partial"), "acct", "zone-1")).To(Succeed())
		Expect(requests).To(HaveLen(2))
		Expect(requests[0].method + " " + requests[0].uri).To(Equal("PATCH /zones/zone-1"))
		Expect(requests[0].body).To(MatchJSON(`{"type":"partial"}`))
		Expect(requests[1].method + " " + requests[1].uri).To(Equal("DELETE /zones/zone-1"))
	})
})
