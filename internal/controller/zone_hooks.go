/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	"github.com/cloudflare/cloudflare-go/v7/zones"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

//+kubebuilder:rbac:groups=kflare.dev,resources=dnsrecords;workerroutes;wafcustomrules;ratelimitrules;managedrulesets,verbs=get;list;watch

// zoneObject and zoneListed are what a Zone's calls return, and its list holds.
type (
	zoneObject = zones.Zone
	zoneListed = zones.Zone
)

// ZoneAPI is the part of cloudflare-go v7's zones.ZoneService a Zone calls,
// and the change of plan its hooks make; tests inject a fake.
type ZoneAPI interface {
	New(ctx context.Context, params zones.ZoneNewParams, opts ...option.RequestOption) (*zones.Zone, error)
	Get(ctx context.Context, query zones.ZoneGetParams, opts ...option.RequestOption) (*zones.Zone, error)
	List(ctx context.Context, query zones.ZoneListParams,
		opts ...option.RequestOption) (*pagination.V4PagePaginationArray[zones.Zone], error)
	Edit(ctx context.Context, params zones.ZoneEditParams, opts ...option.RequestOption) (*zones.Zone, error)
	Delete(ctx context.Context, params zones.ZoneDeleteParams,
		opts ...option.RequestOption) (*zones.ZoneDeleteResponse, error)
	// SetPlan subscribes the zone to ratePlan: a new subscription for a zone
	// that has none, a change of its own for one that has.
	SetPlan(ctx context.Context, zoneID, ratePlan string, subscribed bool) error
}

// zoneService is cloudflare-go v7's zone service with the change of plan a
// Zone's hooks make, through its service of subscriptions.
type zoneService struct {
	*zones.ZoneService
}

func (s *zoneService) SetPlan(ctx context.Context, zoneID, ratePlan string, subscribed bool) error {
	var subscription shared.SubscriptionParam
	subscription.RatePlan.Value.ID.Value, subscription.RatePlan.Value.ID.Present = shared.RatePlanID(ratePlan), true
	subscription.RatePlan.Present = true
	if subscribed {
		params := zones.SubscriptionUpdateParams{Subscription: subscription}
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		_, err := s.Subscriptions.Update(ctx, params)
		return err
	}
	params := zones.SubscriptionNewParams{Subscription: subscription}
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	_, err := s.Subscriptions.New(ctx, params)
	return err
}

// defaultZoneAPI is the production factory: cloudflare-go v7's
// zones.ZoneService, built from cfpkg.New's options for the token.
func defaultZoneAPI(token string) (ZoneAPI, error) {
	client, err := cfpkg.New(token)
	if err != nil {
		return nil, err
	}
	return &zoneService{ZoneService: zones.NewZoneService(client.V7Options()...)}, nil
}

// zoneRatePlans maps spec.plan to the rate plan IDs of the zone subscription
// API, which kflare has always sent and Cloudflare takes, though v7 lists
// other IDs. Cloudflare reports the current plan by the spec.plan names
// (plan.legacy_id).
var zoneRatePlans = map[string]string{
	"free":       "CF_FREE",
	"pro":        "CF_PRO",
	"business":   "CF_BIZ",
	"enterprise": "CF_ENT",
}

// zoneKind describes Zones to the shared CRUD reconciler. A Zone creates its
// zone or, as its adoption policy allows, adopts the account's zone with the
// same name, which another Zone may name too: two namespaces can each hold a
// Zone for one Cloudflare zone. It changes the zone's type in place, and its
// plan through its hooks. A zone deleted outside kflare is
// created again. A Zone waits for the resources that use it before it is
// deleted.
var zoneKind = crudResourceKind[*cloudflarev1alpha1.Zone, ZoneAPI, zoneObject, zoneListed]{
	name:      "Zone",
	noun:      "zone",
	newObject: func() *cloudflarev1alpha1.Zone { return &cloudflarev1alpha1.Zone{} },
	newList:   func() client.ObjectList { return &cloudflarev1alpha1.ZoneList{} },

	accountRef:     func(obj *cloudflarev1alpha1.Zone) string { return obj.Spec.AccountRef.Name },
	key:            func(obj *cloudflarev1alpha1.Zone) string { return obj.Spec.Name },
	claimLabel:     cloudflarev1alpha1.ZoneIDLabel,
	conflictReason: reasonNameConflict,
	sharedObjects:  true,
	statusID:       func(obj *cloudflarev1alpha1.Zone) string { return obj.Status.CloudflareMetadata.ZoneID },
	observe:        observeZone,

	id: func(current *zones.Zone) string { return current.ID },
	differences: func(obj *cloudflarev1alpha1.Zone, current *zones.Zone, _ map[string]string) []string {
		if string(current.Type) != desiredZoneType(obj) {
			return []string{"type"}
		}
		return nil
	},
	listedID:  func(listed *zones.Zone) string { return listed.ID },
	listedKey: func(listed *zones.Zone) string { return listed.Name },

	get: func(ctx context.Context, api ZoneAPI, _ *cloudflarev1alpha1.Zone, _, id string) (*zones.Zone, error) {
		return getZone(ctx, api, id)
	},
	listAll: listAccountZones,
	create: func(ctx context.Context, api ZoneAPI, accountID string, obj *cloudflarev1alpha1.Zone,
		_ map[string]string) (*zones.Zone, error) {
		var params zones.ZoneNewParams
		params.Account.Value.ID.Value, params.Account.Value.ID.Present = accountID, true
		params.Account.Present = true
		params.Name.Value, params.Name.Present = obj.Spec.Name, true
		params.Type.Value, params.Type.Present = zones.Type(desiredZoneType(obj)), true
		// v7's params have no jump_start: scanning for the domain's existing
		// DNS records, which kflare has always asked for.
		return api.New(ctx, params, option.WithJSONSet("jump_start", true))
	},
	update: func(ctx context.Context, api ZoneAPI, obj *cloudflarev1alpha1.Zone, _, id string,
		_ map[string]string) (*zones.Zone, error) {
		var params zones.ZoneEditParams
		params.ZoneID.Value, params.ZoneID.Present = id, true
		params.Type.Value, params.Type.Present = zones.ZoneEditParamsType(desiredZoneType(obj)), true
		return api.Edit(ctx, params)
	},
	delete: func(ctx context.Context, api ZoneAPI, _ *cloudflarev1alpha1.Zone, _, id string) error {
		var params zones.ZoneDeleteParams
		params.ZoneID.Value, params.ZoneID.Present = id, true
		_, err := api.Delete(ctx, params)
		return err
	},

	dependents: zoneDependents,
	hooks: crudHooks[*cloudflarev1alpha1.Zone, ZoneAPI, zoneObject]{
		synced:      syncZonePlan,
		differences: zoneDifferences,
	},
}

// zoneDifferences names the spec fields whose value a zone does not hold: its
// type, and the plan syncZonePlan would subscribe it to.
func zoneDifferences(zone *cloudflarev1alpha1.Zone, current *zones.Zone, _ map[string]string) []string {
	var fields []string
	if string(current.Type) != desiredZoneType(zone) {
		fields = append(fields, "type")
	}
	if _, drifted := zonePlanDrift(zone, current); drifted {
		fields = append(fields, "plan")
	}
	return fields
}

// observeZone records a zone in status.
func observeZone(zone *cloudflarev1alpha1.Zone, current *zones.Zone) {
	metadata := &zone.Status.CloudflareMetadata
	metadata.ZoneID = current.ID
	metadata.NameServers = current.NameServers
	metadata.Status = string(current.Status)
	plans := zonePlansOf(current)
	metadata.Plan = plans.Plan.LegacyID
	metadata.PendingPlan = plans.Pending.LegacyID
}

// zonePlans is what Cloudflare reports of a zone's plan: the one it is on, and
// a change scheduled for the end of the billing period. v7 marks its
// Zone.Plan deprecated, as a plan changes through the subscription API (as
// kflare's does), and its Zone has no plan_pending.
type zonePlans struct {
	Plan struct {
		LegacyID     string `json:"legacy_id"`
		IsSubscribed bool   `json:"is_subscribed"`
	} `json:"plan"`
	Pending struct {
		LegacyID string `json:"legacy_id"`
	} `json:"plan_pending"`
}

// zonePlansOf reads zone's plans from its JSON. A zone v7 read is valid JSON;
// one built in code has none, and no plan.
func zonePlansOf(zone *zones.Zone) zonePlans {
	var plans zonePlans
	_ = json.Unmarshal([]byte(zone.JSON.RawJSON()), &plans)
	return plans
}

func getZone(ctx context.Context, api ZoneAPI, id string) (*zones.Zone, error) {
	var params zones.ZoneGetParams
	params.ZoneID.Value, params.ZoneID.Present = id, true
	return api.Get(ctx, params)
}

// listAccountZones returns the account's zone named as the resource's spec
// says: a name and an account hold one zone at most, so the list is one page.
// The token may reach several accounts, and the same domain can exist in more
// than one of them (for example while it moves between accounts), so a zone
// from another account must never be adopted: deleting this resource would
// delete it. The list asks for the account's zones, and the result is checked
// too.
func listAccountZones(ctx context.Context, api ZoneAPI, obj *cloudflarev1alpha1.Zone,
	accountID string) (*pagination.SinglePage[zones.Zone], error) {
	var params zones.ZoneListParams
	params.Name.Value, params.Name.Present = obj.Spec.Name, true
	params.Account.Value.ID.Value, params.Account.Value.ID.Present = accountID, true
	params.Account.Present = true
	listed, err := api.List(ctx, params)
	if err != nil {
		return nil, err
	}
	page := &pagination.SinglePage[zones.Zone]{}
	for _, zone := range listed.Result {
		if zone.Account.ID == accountID {
			page.Result = append(page.Result, zone)
		}
	}
	return page, nil
}

// syncZonePlan subscribes the zone to spec.plan, when it is set and differs.
func syncZonePlan(ctx context.Context, c client.Client, api ZoneAPI, zone *cloudflarev1alpha1.Zone, _ string,
	current *zones.Zone) (ctrl.Result, bool, error) {
	ratePlan, drifted := zonePlanDrift(zone, current)
	if !drifted {
		return ctrl.Result{}, false, nil
	}
	plan := zonePlansOf(current).Plan
	// A zone on the free plan has no subscription yet, so it needs one
	// created; a paid zone's subscription is updated in place.
	if err := api.SetPlan(ctx, current.ID, ratePlan, plan.IsSubscribed); err != nil {
		result, err := handleCloudflareError(ctx, c, zone, err)
		return result, true, err
	}
	recordDriftCorrection("Zone", zone)
	log.FromContext(ctx).Info("Changed zone plan", "zoneID", current.ID, "from", plan.LegacyID,
		"to", zone.Spec.Plan)

	// Read the zone again so status shows the new (or pending) plan.
	updated, err := getZone(ctx, api, current.ID)
	if err != nil {
		result, err := handleCloudflareError(ctx, c, zone, err)
		return result, true, err
	}
	observeZone(zone, updated)
	return ctrl.Result{}, false, nil
}

// zonePlanDrift returns the rate plan to subscribe cfZone to, or false when
// spec.plan is unset or Cloudflare already has it, either as the current
// plan or as a change scheduled for the end of the billing period.
func zonePlanDrift(zone *cloudflarev1alpha1.Zone, cfZone *zones.Zone) (string, bool) {
	desired, plans := zone.Spec.Plan, zonePlansOf(cfZone)
	if desired == "" || desired == plans.Plan.LegacyID || desired == plans.Pending.LegacyID {
		return "", false
	}
	return zoneRatePlans[desired], true
}

// desiredZoneType returns spec.type, or "full" when it is unset.
func desiredZoneType(zone *cloudflarev1alpha1.Zone) string {
	if zone.Spec.Type == "" {
		return "full"
	}
	return zone.Spec.Type
}

// isZoneReady reports whether zone has a zone ID and is Ready. For a resource
// kflare only observes (forObserved), an observed Zone whose zone differs from
// its spec is ready too: the zone is there, and reading its objects changes
// nothing. A resource kflare manages waits, as for any Zone that is not Ready.
func isZoneReady(zone *cloudflarev1alpha1.Zone, forObserved bool) bool {
	ready := meta.FindStatusCondition(zone.GetConditions(), cloudflarev1alpha1.ConditionReady)
	return zone.Status.CloudflareMetadata.ZoneID != "" && ready != nil &&
		(ready.Status == metav1.ConditionTrue || (forObserved && ready.Reason == reasonDriftDetected))
}

// readyZone returns the Zone name in obj's namespace once it is ready, or why
// obj waits for it. The Zone watch re-triggers obj when that changes.
func readyZone(ctx context.Context, c client.Reader, obj client.Object, name string) (*cloudflarev1alpha1.Zone,
	*conditionError) {
	zone := &cloudflarev1alpha1.Zone{}
	what := fmt.Sprintf("Zone %q", name)
	key := types.NamespacedName{Name: name, Namespace: obj.GetNamespace()}
	if condErr := getReference(ctx, c, key, zone, what, "ZoneNotFound"); condErr != nil {
		return nil, condErr
	}
	observed, _ := reconciler.Observed(obj)
	if !isZoneReady(zone, observed) {
		return nil, &conditionError{Reason: "ZoneNotReady", Message: what + " is not ready"}
	}
	return zone, nil
}

// deletionZone returns the Zone name in obj's namespace, whose account obj's
// deletion calls Cloudflare with. It returns nil when there is none to call
// with, and the Cloudflare object stays: the Zone waits for its dependents,
// so it is gone only if its finalizer was removed by hand, or it is outside
// the installation's scope (leaveCloudflareObject).
func deletionZone(ctx context.Context, c client.Reader, obj conditionedObject, name string) (*cloudflarev1alpha1.Zone,
	error) {
	zone := &cloudflarev1alpha1.Zone{}
	key := types.NamespacedName{Name: name, Namespace: obj.GetNamespace()}
	err := c.Get(ctx, key, zone)
	if condErr := outsideReference(ctx, key, zone, fmt.Sprintf("Zone %q", name), err); condErr != nil {
		return nil, leaveCloudflareObject(ctx, obj, condErr)
	}
	if apierrors.IsNotFound(err) {
		log.FromContext(ctx).Info("Zone is gone, leaving the Cloudflare object", "zone", name)
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return zone, nil
}
