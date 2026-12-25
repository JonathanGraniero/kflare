/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// A settings kind's resources each configure one product's settings in a
// zone, such as its managed transforms. The settings always exist, so a
// resource neither creates nor deletes them: it writes the values its spec
// sets, and resets them to Cloudflare's defaults when it is deleted. kflare-gen
// generates every settings kind, supplying its settingsKind, and they all
// reconcile the same way:
//
//   - One resource configures a zone's settings of a kind, of those whose Zones
//     point at the zone, in any namespace: the one that configures them
//     already, whose status records the zone, or else the oldest (by creation
//     time, then namespace and name). The others report AlreadyConfigured, and
//     check again every minute and when one of them is deleted.
//   - Settings that hold another value than a zone nobody has configured
//     (settingsKind.unconfigured) were configured outside kflare: a resource
//     takes them over only as its adoption policy allows (adoption.go), and
//     leaves them as they are when it is deleted unless its deletion policy
//     says delete. Otherwise it writes them, having recorded the zone in its
//     creating annotation, so that a reconcile that wrote them but failed to
//     record it does not take them for someone else's.
//   - Drift is a value the spec sets that Cloudflare holds otherwise. What the
//     spec leaves out is not compared (settingsShape.matches), so kflare never
//     fights Cloudflare over a value it does not manage.
//   - Deleting the resource that configures the settings resets them, unless
//     its deletion policy is retain or it adopted them.
//
// A kind whose service reads and writes each setting by its ID, as
// zones.SettingService does a zone's settings, reads only those its resource
// sets, writes only those that differ, and resets those it set by writing the
// values a zone nobody has configured holds (settings_byid.go). Its status
// records their IDs before it writes them, in place of the creating annotation:
// a setting the spec adds later is checked, and adopted, as the first ones were.

// settingsConflictRetryInterval is how long a resource that does not
// configure its zone's settings waits before checking whether it can.
const settingsConflictRetryInterval = time.Minute

// settingsObject is a kflare resource that configures one product's settings
// in a zone. Every settings kind's API type implements it.
type settingsObject interface {
	conditionedObject
	GetSettingsSpec() *cloudflarev1alpha1.SettingsSpec
	GetSettingsStatus() *cloudflarev1alpha1.SettingsStatus
}

// settingsKind is what the shared settings reconciler needs to know about a
// kind. A is the narrow interface to the cloudflare-go v7 service it calls.
type settingsKind[A any] struct {
	// name is the kind's name, and noun what messages call its settings, as
	// in "ManagedTransform" and "managed transforms".
	name, noun string
	newObject  func() settingsObject
	newList    func() client.ObjectList

	// The kind's calls to Cloudflare, in the zone zoneID: read returns the
	// zone's settings as JSON, as Cloudflare returned them; write writes
	// those obj asks for; reset restores Cloudflare's defaults. A kind whose
	// settings go by their IDs (byID) reads those obj sets, with any that
	// tell whether they were configured, writes those ids names, and resets
	// those obj sets and its status records; another kind's calls leave obj and
	// ids aside.
	read  func(ctx context.Context, api A, zoneID string, obj settingsObject) (string, error)
	write func(ctx context.Context, api A, zoneID string, obj settingsObject, ids []string) error
	reset func(ctx context.Context, api A, zoneID string, obj settingsObject) error
	// desired returns the settings obj asks for, as the JSON write sends.
	desired func(obj settingsObject) ([]byte, error)
	// byID is set for a kind whose service reads and writes each setting by
	// its ID: its settings are a JSON object whose fields are the settings'
	// IDs, and a sync writes only those that differ.
	byID bool

	// shape is what comparing the settings needs to know of them, and
	// unconfigured the values they hold in a zone nobody has configured: a
	// new zone's, or one reset.
	shape        settingsShape
	unconfigured []settingsValue
	// fields names, by its API name, the spec field that sets each setting
	// desired holds at its top: what an observed resource reports differing.
	fields map[string]string
}

// specFields returns the spec fields that set the settings names, which are API
// names, each as it is without one.
func (k settingsKind[A]) specFields(names []string) []string {
	fields := make([]string, 0, len(names))
	for _, name := range names {
		fields = append(fields, cmp.Or(k.fields[name], name))
	}
	return fields
}

// settingsReconciler reconciles the resources of one settings kind. Each
// kind's exported reconciler delegates to one.
type settingsReconciler[A any] struct {
	client.Client
	// apiReader reads from the API server, past the manager's cache, which
	// Client reads from (see upToDate).
	apiReader client.Reader
	kind      settingsKind[A]
	newAPI    func(token string) (A, error)
}

func (r *settingsReconciler[A]) reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	obj := r.kind.newObject()
	if done, result, err := startReconcile(ctx, r.Client, req, obj, true, func() (ctrl.Result, error) {
		return r.reconcileDelete(ctx, obj)
	}); done {
		return result, err
	}

	zone, condErr := readyZone(ctx, r.Client, obj, obj.GetSettingsSpec().ZoneRef.Name)
	if condErr != nil {
		return ctrl.Result{}, updateNotReady(ctx, r.Client, obj, condErr.Reason, condErr.Message)
	}

	zoneID := zone.Status.CloudflareMetadata.ZoneID
	if observed, _ := reconciler.Observed(obj); observed {
		return r.observeOnly(ctx, obj, zone, zoneID)
	}

	// Only one resource of the kind configures a zone's settings. Another
	// forgets the zone and any write it was about to make, so that it checks
	// the settings again before it writes them, once it is the one.
	owner, err := r.owner(ctx, obj, zoneID)
	if err != nil {
		return ctrl.Result{}, err
	}
	if owner != obj {
		if err := clearCreating(ctx, r.Client, obj); err != nil {
			return ctrl.Result{}, err
		}
		obj.GetSettingsStatus().CloudflareMetadata = cloudflarev1alpha1.SettingsCloudflareMetadata{}
		return ctrl.Result{RequeueAfter: settingsConflictRetryInterval}, updateNotReady(ctx, r.Client, obj,
			"AlreadyConfigured", fmt.Sprintf("%s %s/%s configures the %s of zone %s", r.kind.name,
				owner.GetNamespace(), owner.GetName(), r.kind.noun, zoneID))
	}

	account, token, credErr := resolveAccountToken(ctx, r.Client, obj.GetNamespace(), zone.Spec.AccountRef.Name, true)
	if credErr != nil {
		return notReadyRetryAfter(ctx, r.Client, obj, credErr)
	}
	if wait := admit(account, token, obj); wait > 0 {
		return rateLimited(ctx, r.Client, obj, wait)
	}
	api, err := r.newAPI(token)
	if err != nil {
		return invalidToken(ctx, r.Client, obj, err)
	}

	return r.sync(ctx, obj, account.Spec.AccountID, zoneID, api)
}

// sync drives the desired→observed→delta→reconcile loop for one resource: it
// reads the settings of the zone zoneID, of the Cloudflare account accountID,
// and writes those the spec sets only when they differ.
func (r *settingsReconciler[A]) sync(ctx context.Context, obj settingsObject, accountID, zoneID string,
	api A) (ctrl.Result, error) {
	logger := log.FromContext(ctx)
	k := r.kind

	current, err := k.read(ctx, api, zoneID, obj)
	if err != nil {
		return handleCloudflareError(ctx, r.Client, obj, err)
	}

	synced, done, result, err := r.claimSettings(ctx, obj, accountID, zoneID, []byte(current))
	if done || err != nil {
		return result, err
	}

	desired, err := k.desired(obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	matches, err := k.shape.matches(desired, []byte(current))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("comparing the %s of zone %s: %w", k.noun, zoneID, err)
	}
	if !matches {
		// A kind whose settings go by their IDs writes only those that
		// differ.
		var ids []string
		keys := []any{"zoneID", zoneID}
		if k.byID {
			if ids, err = k.shape.differing(desired, []byte(current)); err != nil {
				return ctrl.Result{}, fmt.Errorf("comparing the %s of zone %s: %w", k.noun, zoneID, err)
			}
			keys = append(keys, "settings", ids)
		}
		if err := k.write(ctx, api, zoneID, obj, ids); err != nil {
			return handleCloudflareError(ctx, r.Client, obj, err)
		}
		recordDriftCorrection(k.name, obj)
		logger.Info("Wrote the "+k.noun, keys...)
	}

	obj.GetSettingsStatus().CloudflareMetadata = synced
	return readyWithDriftCheck(ctx, r.Client, obj, "Synced",
		fmt.Sprintf("The configuration of the %s is synced with Cloudflare", k.noun))
}

// claimSettings settles, before a sync writes anything, that the settings of
// the zone zoneID in current, those obj's spec sets, are obj's to write: it
// checks those obj's status does not record, takes over the ones configured
// outside kflare as the adoption policy allows, and records what obj is about
// to do. synced is what status records of them once written. done ends the
// reconcile with result and err.
func (r *settingsReconciler[A]) claimSettings(ctx context.Context, obj settingsObject, accountID, zoneID string,
	current []byte) (synced cloudflarev1alpha1.SettingsCloudflareMetadata, done bool, result ctrl.Result, err error) {
	logger := log.FromContext(ctx)
	k := r.kind
	stop := func(result ctrl.Result, err error) (cloudflarev1alpha1.SettingsCloudflareMetadata, bool, ctrl.Result,
		error) {
		return cloudflarev1alpha1.SettingsCloudflareMetadata{}, true, result, err
	}

	// Settings this resource has not written yet (status names another zone,
	// or none, or leaves out the ID of one the spec sets since) were configured
	// outside kflare when they hold another value than a zone nobody has
	// configured: taking them over takes the adoption policy, unless this
	// resource wrote them and did not record that. Otherwise the resource
	// writes its own, unless the policy is adopt.
	metadata := obj.GetSettingsStatus().CloudflareMetadata
	recorded := metadata.ZoneID == zoneID
	if !recorded {
		metadata = cloudflarev1alpha1.SettingsCloudflareMetadata{}
	}
	synced = cloudflarev1alpha1.SettingsCloudflareMetadata{ZoneID: zoneID}
	unrecorded, added := current, []string(nil)
	if k.byID {
		if synced.Settings, added, unrecorded, err = unrecordedSettings(unrecorded, metadata.Settings); err != nil {
			return stop(ctrl.Result{}, fmt.Errorf("reading the %s of zone %s: %w", k.noun, zoneID, err))
		}
	}
	adopting := false
	if !recorded || len(added) > 0 {
		// A read from before this resource recorded the zone, or marked it
		// creating, would take the settings it wrote for configured outside
		// kflare, and adopt them.
		if fresh, err := upToDate(ctx, r.apiReader, obj, k.newObject()); !fresh || err != nil {
			return stop(ctrl.Result{}, err)
		}
		configured, err := settingsConfigured(unrecorded, k.unconfigured)
		if err != nil {
			return stop(ctrl.Result{}, fmt.Errorf("reading the %s of zone %s: %w", k.noun, zoneID, err))
		}
		what := fmt.Sprintf("A configuration of the %s of zone %s", k.noun, zoneID)
		if recorded {
			what = fmt.Sprintf("A configuration of %s in the %s of zone %s", strings.Join(k.specFields(added), ", "),
				k.noun, zoneID)
		}
		switch {
		case recorded && !configured:
			// The zone is the resource's already: status records them below.
		case !configured:
			if condErr := mayCreate(obj, what); condErr != nil {
				return stop(notReadyRetryAfter(ctx, r.Client, obj, condErr))
			}
			if err := markCreating(ctx, r.Client, obj, zoneID); err != nil {
				return stop(ctrl.Result{}, err)
			}
		case k.byID || !creating(obj, zoneID):
			// A kind whose settings go by their IDs records them in status before
			// it writes any, so the creating annotation alone says nothing of them.
			// A resource that observed them first took them for adopted then:
			// switching it to manage adopts them, as adopt does. On one that
			// configures the zone already, the adopted annotation is about its
			// other settings.
			if recorded || !reconciler.Adopted(obj) {
				elsewhere, err := watchScopeFrom(ctx).accountsElsewhere(ctx, r.Client, accountID)
				if err != nil {
					return stop(ctrl.Result{}, err)
				}
				if condErr := mayAdopt(obj, what, elsewhere); condErr != nil {
					return stop(notReadyRetryAfter(ctx, r.Client, obj, condErr))
				}
			}
			adopting = true
			logger.Info("Adopted the existing configuration of the "+k.noun, "zoneID", zoneID)
		}
	}

	// Record an adoption before writing the settings; the patch re-reads the
	// resource, so it comes before status is set. Once status records the
	// zone, the creating annotation can go.
	switch {
	case adopting:
		if err := markAdopted(ctx, r.Client, obj); err != nil {
			return stop(ctrl.Result{}, err)
		}
	case recorded:
		if err := clearCreating(ctx, r.Client, obj); err != nil {
			return stop(ctrl.Result{}, err)
		}
	}

	// Settings that go by their IDs are recorded before any is written, so that
	// one written by a reconcile that then failed is not taken for someone
	// else's, nor one the spec adds later for the resource's own.
	if k.byID && !equality.Semantic.DeepEqual(obj.GetSettingsStatus().CloudflareMetadata, synced) {
		obj.GetSettingsStatus().CloudflareMetadata = synced
		if err := r.Status().Update(ctx, obj); err != nil {
			return stop(ctrl.Result{}, err)
		}
	}
	return synced, false, ctrl.Result{}, nil
}

// observeOnly is reconcile for a resource kflare only observes
// (reconciler.Observed): it reads the zone's settings and reports InSync, or
// DriftDetected with the spec fields whose settings differ, never their
// values. It writes nothing to Cloudflare, records no zone in status and takes
// no part in choosing the resource that configures the zone (owner). Settings
// configured outside kflare mark it adopted, so that a later switch to manage
// takes them over and keeps them on deletion, as adopting does; settings it
// configured itself stay its own.
func (r *settingsReconciler[A]) observeOnly(ctx context.Context, obj settingsObject,
	zone *cloudflarev1alpha1.Zone, zoneID string) (ctrl.Result, error) {
	k := r.kind
	account, token, credErr := resolveAccountToken(ctx, r.Client, obj.GetNamespace(), zone.Spec.AccountRef.Name, true)
	if credErr != nil {
		return notReadyRetryAfter(ctx, r.Client, obj, credErr)
	}
	if wait := admit(account, token, obj); wait > 0 {
		return rateLimited(ctx, r.Client, obj, wait)
	}
	api, err := r.newAPI(token)
	if err != nil {
		return invalidToken(ctx, r.Client, obj, err)
	}
	current, err := k.read(ctx, api, zoneID, obj)
	if err != nil {
		return handleCloudflareError(ctx, r.Client, obj, err)
	}

	recorded := obj.GetSettingsStatus().CloudflareMetadata.ZoneID == zoneID
	if !recorded && !creating(obj, zoneID) {
		configured, err := settingsConfigured([]byte(current), k.unconfigured)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("reading the %s of zone %s: %w", k.noun, zoneID, err)
		}
		if configured {
			if err := markAdopted(ctx, r.Client, obj); err != nil {
				return ctrl.Result{}, err
			}
		}
	}

	desired, err := k.desired(obj)
	if err != nil {
		return ctrl.Result{}, err
	}
	differing, err := k.shape.differing(desired, []byte(current))
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("comparing the %s of zone %s: %w", k.noun, zoneID, err)
	}
	what := fmt.Sprintf("The configuration of the %s of zone %s", k.noun, zoneID)
	if len(differing) > 0 {
		return observedNotReady(ctx, r.Client, obj, &conditionError{
			Reason: reasonDriftDetected,
			Message: fmt.Sprintf("%s differs from the spec in: %s. kflare only observes this resource, and changes "+
				"nothing in Cloudflare", what, strings.Join(k.specFields(differing), ", ")),
		})
	}
	return readyWithDriftCheck(ctx, r.Client, obj, reasonInSync, what+" matches the spec; kflare only observes it")
}

// owner returns the resource of the kind that configures the settings of
// zoneID, obj or another, of those whose Zones point at the zone, in any
// namespace, since Zones in different namespaces can point at the same
// Cloudflare zone: the one whose status records the zone, which keeps it even
// from an older one whose Zone becomes ready later, or else the oldest. When
// several record it, as two resources that synced at once may, the oldest of
// those. A resource being deleted keeps the settings until it is gone, so that
// it cannot reset what another one just wrote.
func (r *settingsReconciler[A]) owner(ctx context.Context, obj settingsObject, zoneID string) (settingsObject,
	error) {
	others, err := reconciler.List[settingsObject](ctx, r.Client, r.kind.newList())
	if err != nil {
		return nil, err
	}
	owner := obj
	zoneIDs := map[types.NamespacedName]string{}
	for _, other := range others {
		// The list's copy of obj may be older than obj, which is the one to go
		// by.
		// An observed resource configures nothing: it never becomes the owner,
		// nor keeps another from becoming it.
		if observed, err := reconciler.Observed(other); observed || err != nil ||
			client.ObjectKeyFromObject(other) == client.ObjectKeyFromObject(obj) ||
			!settingsPrecede(other, owner, zoneID) {
			continue
		}
		key := types.NamespacedName{Name: other.GetSettingsSpec().ZoneRef.Name, Namespace: other.GetNamespace()}
		id, seen := zoneIDs[key]
		if !seen {
			zone := &cloudflarev1alpha1.Zone{}
			if err := r.Get(ctx, key, zone); err != nil && !apierrors.IsNotFound(err) {
				return nil, err
			}
			id = zone.Status.CloudflareMetadata.ZoneID
			zoneIDs[key] = id
		}
		if id == zoneID {
			owner = other
		}
	}
	return owner, nil
}

// settingsPrecede reports whether a configures the settings of zoneID before
// b: a resource whose status records the zone comes before one whose status
// does not, then the older one.
func settingsPrecede(a, b settingsObject, zoneID string) bool {
	aRecords := a.GetSettingsStatus().CloudflareMetadata.ZoneID == zoneID
	bRecords := b.GetSettingsStatus().CloudflareMetadata.ZoneID == zoneID
	if aRecords != bRecords {
		return aRecords
	}
	return settingsOlder(a, b)
}

// settingsOlder orders resources by creation time, then by namespace and
// name.
func settingsOlder(a, b client.Object) bool {
	at, bt := a.GetCreationTimestamp(), b.GetCreationTimestamp()
	if !at.Equal(&bt) {
		return at.Before(&bt)
	}
	if a.GetNamespace() != b.GetNamespace() {
		return a.GetNamespace() < b.GetNamespace()
	}
	return a.GetName() < b.GetName()
}

// reconcileDelete handles the deletion lifecycle: unless the settings are
// retained (the retain policy, or settings this resource adopted), it resets
// them, then removes the finalizer.
func (r *settingsReconciler[A]) reconcileDelete(ctx context.Context, obj settingsObject) (ctrl.Result, error) {
	// An observed resource leaves the settings as they are, whatever its
	// deletion policy.
	if observed, _ := reconciler.Observed(obj); observed {
		_, err := reconciler.RemoveFinalizer(ctx, r.Client, obj)
		return ctrl.Result{}, err
	}
	return deleteUnlessRetained(ctx, r.Client, obj, func() error { return r.resetSettings(ctx, obj) })
}

// resetSettings restores Cloudflare's defaults in the zone whose settings obj
// configures, when it still configures them: the zone of its last sync, or,
// without one, the zone its creating annotation names, whose settings a sync
// may have written before failing to record them, with its Zone's account
// (deletionZone).
func (r *settingsReconciler[A]) resetSettings(ctx context.Context, obj settingsObject) error {
	logger := log.FromContext(ctx)
	zoneID := obj.GetSettingsStatus().CloudflareMetadata.ZoneID
	if zoneID == "" {
		zoneID = obj.GetAnnotations()[reconciler.CreatingAnnotation]
	}
	if zoneID == "" {
		return nil
	}

	zone, err := deletionZone(ctx, r.Client, obj, obj.GetSettingsSpec().ZoneRef.Name)
	if zone == nil || err != nil {
		return err
	}
	owner, err := r.owner(ctx, obj, zoneID)
	if err != nil {
		return err
	}
	if owner != obj {
		return nil
	}

	account, token, credErr := resolveAccountToken(ctx, r.Client, obj.GetNamespace(), zone.Spec.AccountRef.Name, false)
	if credErr != nil {
		return leaveCloudflareObject(ctx, obj, credErr)
	}
	if wait := admit(account, token, obj); wait > 0 {
		return &cleanupDeferred{wait: wait}
	}
	api, err := r.newAPI(token)
	if err != nil {
		return err
	}
	if err := r.kind.reset(ctx, api, zoneID, obj); err != nil && !cfpkg.IsNotFound(err) {
		return err
	}
	logger.Info("Reset the "+r.kind.noun, "zoneID", zoneID)
	return nil
}

// setup registers the kind's controller, with rec as its reconciler. It
// watches Zones, so a resource waiting for its Zone is reconciled once the
// Zone is ready, and the deletion of the kind's resources, so that another
// resource takes the deleted one's settings over at once.
func (r *settingsReconciler[A]) setup(mgr ctrl.Manager, rec reconcile.Reconciler) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(r.kind.newObject()).
		Watches(&cloudflarev1alpha1.Zone{}, handler.EnqueueRequestsFromMapFunc(r.resourcesForZone)).
		Watches(r.kind.newObject(), handler.EnqueueRequestsFromMapFunc(r.othersInZoneOf),
			builder.WithPredicates(deletesOnly)).
		Complete(withControllerName(r.kind.name, rec))
}

// resourcesForZone maps a Zone event to the kind's resources that use it.
func (r *settingsReconciler[A]) resourcesForZone(ctx context.Context, zone client.Object) []reconcile.Request {
	return r.resourcesWhere(ctx, []client.ListOption{client.InNamespace(zone.GetNamespace())},
		func(obj settingsObject) bool { return obj.GetSettingsSpec().ZoneRef.Name == zone.GetName() })
}

// othersInZoneOf maps the deletion of a resource of the kind to the others
// that may configure its zone's settings now: those last synced to the same
// Cloudflare zone, and those not synced, which include every one that
// reported AlreadyConfigured.
func (r *settingsReconciler[A]) othersInZoneOf(ctx context.Context, deleted client.Object) []reconcile.Request {
	resource, ok := deleted.(settingsObject)
	if !ok {
		return nil
	}
	zoneID := resource.GetSettingsStatus().CloudflareMetadata.ZoneID
	return r.resourcesWhere(ctx, nil, func(obj settingsObject) bool {
		synced := obj.GetSettingsStatus().CloudflareMetadata.ZoneID
		return zoneID == "" || synced == "" || synced == zoneID
	})
}

// resourcesWhere returns a request for each of the kind's resources, listed
// with opts, that match accepts.
func (r *settingsReconciler[A]) resourcesWhere(ctx context.Context, opts []client.ListOption,
	match func(settingsObject) bool) []reconcile.Request {
	return reconciler.RequestsWhere(ctx, r.Client, r.kind.newList(), opts, match)
}
