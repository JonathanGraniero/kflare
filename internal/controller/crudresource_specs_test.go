/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// The specs every generated kind runs. kflare-gen writes a table per kind
// (zz_generated.<kind>_test.go): a fake of its cloudflare-go v7 service on
// fakeCRUDStore, a valid resource from the kind's sample, and edits of it.
// describeCRUDKind runs the shared CRUD reconciler's lifecycle against them:
// the finalizer, credentials and the Zone, creation and its claim, an idle
// reconcile that writes nothing, adoption and its conflict, recreation,
// updates in place, the references to other kinds, errors, deletion, its
// blockers and the retain policy. It also checks the CRD: every immutable
// field, and values its validation refuses.

// fakeCRUDStore is an in-memory Cloudflare account's, or zone's, objects of
// one kind. Each generated fake converts its service's params into calls on
// it. Like Cloudflare, it returns 404 for an unknown ID, refuses a page larger
// than pageSize and a second object under a key that is its ID (an R2
// bucket's name), and keeps objects apart by their address (an R2 bucket's
// jurisdiction); like cloudflare-go, it refuses a call without its parent's
// ID.
type fakeCRUDStore[R any] struct {
	// objects are the objects at the address the sample names, scope, by ID;
	// elsewhere holds those at other addresses, by scope.
	objects   map[string]R
	elsewhere map[string]map[string]R
	scope     string
	nextID    int
	pageSize  int64
	// pageCap, when set, is the most objects a page holds, however many a list
	// asks for: Cloudflare reports the per_page it served.
	pageCap int64

	createErr, getErr, listErr, updateErr, deleteErr error

	// parentIDs holds the account's or zone's ID of each call, and listPages
	// the page each list asks for: 1 for a list that is never paged.
	parentIDs []string
	listPages []int64
	writes    int
	// sent holds the params of each New, in order.
	sent []any
	// extra holds what a kind's hooks' fake keeps.
	extra any

	// mu makes the store answer one call at a time, so that reconciles may
	// call it at once. arrive, when set, runs as each call starts, with its
	// name (create, get, list, update or delete), before it waits for another.
	mu     sync.Mutex
	arrive func(call string)
}

// enter starts a call: it runs arrive and takes the store for the call. The
// function it returns ends the call.
func (s *fakeCRUDStore[R]) enter(call string) (leave func()) {
	if s.arrive != nil {
		s.arrive(call)
	}
	s.mu.Lock()
	return s.mu.Unlock
}

func newFakeCRUDStore[R any](pageSize int64, scope string) *fakeCRUDStore[R] {
	return &fakeCRUDStore[R]{objects: map[string]R{}, elsewhere: map[string]map[string]R{}, scope: scope,
		pageSize: pageSize}
}

// at returns the objects at the address scope.
func (s *fakeCRUDStore[R]) at(scope string) map[string]R {
	if scope == s.scope {
		return s.objects
	}
	if s.elsewhere[scope] == nil {
		s.elsewhere[scope] = map[string]R{}
	}
	return s.elsewhere[scope]
}

// parent records the account's or zone's ID a call names.
func (s *fakeCRUDStore[R]) parent(id string) error {
	s.parentIDs = append(s.parentIDs, id)
	if id == "" {
		return errors.New("missing required parent ID")
	}
	return nil
}

func fakeCRUDNotFound(method, parentID, id string) error {
	return v7APIError(method, fmt.Sprintf("parents/%s/objects/%s", parentID, id), http.StatusNotFound, 1000,
		"not found")
}

// create stores the object build returns at scope, under id, or a new ID
// when id is empty.
func (s *fakeCRUDStore[R]) create(parentID, scope, id string, build func(id string) R) (*R, error) {
	defer s.enter("create")()
	if err := s.parent(parentID); err != nil {
		return nil, err
	}
	s.writes++
	if s.createErr != nil {
		return nil, s.createErr
	}
	objects := s.at(scope)
	if id == "" {
		s.nextID++
		id = fmt.Sprintf("id-%d", s.nextID)
	} else if _, taken := objects[id]; taken {
		return nil, v7APIError(http.MethodPost, fmt.Sprintf("parents/%s/objects", parentID), http.StatusConflict,
			1000, "already exists")
	}
	object := build(id)
	objects[id] = object
	return &object, nil
}

func (s *fakeCRUDStore[R]) get(parentID, scope, id string) (*R, error) {
	defer s.enter("get")()
	if err := s.parent(parentID); err != nil {
		return nil, err
	}
	if s.getErr != nil {
		return nil, s.getErr
	}
	object, ok := s.at(scope)[id]
	if !ok {
		return nil, fakeCRUDNotFound(http.MethodGet, parentID, id)
	}
	return &object, nil
}

// fakeList returns a page of s's objects at scope, in the order of their IDs,
// each as listed shows it.
func fakeList[R any, L any](s *fakeCRUDStore[R], parentID, scope string, page, perPage int64,
	listed func(*R) L) (*pagination.V4PagePaginationArray[L], error) {
	defer s.enter("list")()
	if err := s.parent(parentID); err != nil {
		return nil, err
	}
	s.listPages = append(s.listPages, page)
	if s.listErr != nil {
		return nil, s.listErr
	}
	if perPage > s.pageSize {
		return nil, v7APIError(http.MethodGet, fmt.Sprintf("parents/%s/objects", parentID), http.StatusBadRequest,
			1000, fmt.Sprintf("per_page must be no greater than %d", s.pageSize))
	}
	if s.pageCap > 0 {
		perPage = min(perPage, s.pageCap)
	}
	objects := s.at(scope)
	ids := slices.Sorted(maps.Keys(objects))
	start := min(max(page-1, 0)*perPage, int64(len(ids)))
	end := min(start+perPage, int64(len(ids)))
	res := &pagination.V4PagePaginationArray[L]{
		ResultInfo: pagination.V4PagePaginationArrayResultInfo{Page: page, PerPage: perPage},
	}
	for _, id := range ids[start:end] {
		object := objects[id]
		res.Result = append(res.Result, listed(&object))
	}
	return res, nil
}

// fakeListAll returns all of s's objects at scope, in the order of their IDs,
// each as listed shows it, in the one page of a list that is never paged.
func fakeListAll[R any, L any](s *fakeCRUDStore[R], parentID, scope string,
	listed func(*R) L) (*pagination.SinglePage[L], error) {
	defer s.enter("list")()
	if err := s.parent(parentID); err != nil {
		return nil, err
	}
	s.listPages = append(s.listPages, 1)
	if s.listErr != nil {
		return nil, s.listErr
	}
	objects := s.at(scope)
	res := &pagination.SinglePage[L]{}
	for _, id := range slices.Sorted(maps.Keys(objects)) {
		object := objects[id]
		res.Result = append(res.Result, listed(&object))
	}
	return res, nil
}

// update applies apply to the object id at scope.
func (s *fakeCRUDStore[R]) update(parentID, scope, id string, apply func(*R)) (*R, error) {
	defer s.enter("update")()
	if err := s.parent(parentID); err != nil {
		return nil, err
	}
	s.writes++
	if s.updateErr != nil {
		return nil, s.updateErr
	}
	objects := s.at(scope)
	object, ok := objects[id]
	if !ok {
		return nil, fakeCRUDNotFound(http.MethodPut, parentID, id)
	}
	apply(&object)
	objects[id] = object
	return &object, nil
}

func (s *fakeCRUDStore[R]) delete(parentID, scope, id string) error {
	defer s.enter("delete")()
	if err := s.parent(parentID); err != nil {
		return err
	}
	s.writes++
	if s.deleteErr != nil {
		return s.deleteErr
	}
	objects := s.at(scope)
	if _, ok := objects[id]; !ok {
		return fakeCRUDNotFound(http.MethodDelete, parentID, id)
	}
	delete(objects, id)
	return nil
}

// clearedStatus returns obj without its status, as a resource whose first
// status update failed has none.
func clearedStatus[O conditionedObject, A any, R any, L any](k crudResourceKind[O, A, R, L], obj O) O {
	cleared := k.newObject()
	cleared.SetName(obj.GetName())
	cleared.SetNamespace(obj.GetNamespace())
	cleared.SetResourceVersion(obj.GetResourceVersion())
	return cleared
}

// crudKindReconciler is a generated kind's reconciler.
type crudKindReconciler[O conditionedObject, A any, R any, L any] interface {
	reconcile.Reconciler
	SetupWithManager(mgr ctrl.Manager) error
	crud() *crudResourceReconciler[O, A, R, L]
}

// crudSpecEdit is an edit of a generated kind's sample spec: of field, as
// what describes it. setup, when set, prepares the resource the edit starts
// from, before it is created.
type crudSpecEdit[O any] struct {
	field, what string
	setup, edit func(O)
}

// crudScopeEdit is an edit of a field that names a resource's object in every
// call, besides the account and the ID, and the fake's scope for the address
// it leads to.
type crudScopeEdit[O any] struct {
	crudSpecEdit[O]
	scope string
}

// crudRefSpec is a spec field of a generated kind that references a resource
// of another kind: field, referencing a kind, as the table describes it.
type crudRefSpec[O any] struct {
	field, kind string
	// name is the resource the sample references: "" when the sample leaves
	// the reference unset, which only an optional one can be.
	name     string
	optional bool
	// set points a resource's reference at the resource name, or unsets it
	// for "".
	set func(obj O, name string)
}

// crudReferencedKinds builds, by kind, a valid resource at key that generated
// kinds reference, using the CloudflareAccount account, and returns it with
// the value a reference to it gives. That value differs from its name, as a
// Worker's name may differ from its WorkerScript's.
var crudReferencedKinds = map[string]func(key types.NamespacedName, account string) (conditionedObject, string){
	"WorkerScript": func(key types.NamespacedName, account string) (conditionedObject, string) {
		ws := &cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
			Spec: cloudflarev1alpha1.WorkerScriptSpec{
				AccountRef: corev1.LocalObjectReference{Name: account},
				WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
					Name:   "worker-" + key.Name,
					Script: new("export default { fetch() { return new Response('ok') } }"),
				},
			},
		}
		return ws, ws.Spec.Name
	},
}

// crudKindSpecs is the table kflare-gen writes for a generated kind.
type crudKindSpecs[O conditionedObject, A any, R any, L any] struct {
	kind crudResourceKind[O, A, R, L]
	// keyField is the spec field a resource adopts an object by, and
	// pageSize the most objects a page of the list holds: 0 for a kind that
	// never lists. scope is the address of the sample's object, as the fake
	// keeps objects apart by it.
	keyField string
	pageSize int64
	scope    string
	// claimLabel and conflictReason are the entry's, copies of the kind's
	// own.
	claimLabel, conflictReason string
	// newReconciler returns the kind's reconciler, with newAPI as its
	// factory: nil for the production one.
	newReconciler func(c client.Client, newAPI func(string) (A, error)) crudKindReconciler[O, A, R, L]
	// newFake returns the kind's fake service on store.
	newFake func(store *fakeCRUDStore[R]) A
	// defaultAPI is the production factory, and service an empty value of
	// the cloudflare-go v7 service it returns.
	defaultAPI func(token string) (A, error)
	service    any
	// newResource returns a resource at key, in parent, the CloudflareAccount
	// or, for a zone's kind, the Zone it names, with the sample's spec.
	newResource func(key types.NamespacedName, parent string) O
	// seed returns an object with id and key, as Cloudflare would hold it for
	// the sample, given what its references give (refs).
	seed func(id, key string, refs map[string]string) R
	// created reports whether an object holds every field of a resource's
	// spec that Cloudflare reports, those set at creation only included, and
	// what its references give.
	created func(obj O, refs map[string]string, current *R) bool
	// sent reports whether New's params hold every field of a resource's spec,
	// those the object does not report included, what its references give
	// and the fixed values; observed whether status records the object;
	// defaulted, nil for a spec without defaults, whether the API server
	// applied them.
	sent      func(obj O, refs map[string]string, params any) bool
	observed  func(obj O, current *R) bool
	defaulted func(obj O) bool
	// changes edit each field Update takes, immutable each field it does not
	// (accountRef or zoneRef first), and invalid set values the CRD refuses.
	// elsewhere moves the sample to another address: nil for a kind whose
	// objects the parent and the ID name alone.
	changes, immutable, invalid []crudSpecEdit[O]
	elsewhere                   *crudScopeEdit[O]
	// references are the spec's references to resources of other kinds.
	references []crudRefSpec[O]
	// inZoneNamespace points a resource's zoneRef at a Zone in namespace: nil
	// for a kind whose resources name a Zone in their own namespace only.
	inZoneNamespace func(obj O, namespace string)
	// deletionBlockers are the entry's, a copy of the kind's own.
	deletionBlockers []deletionBlocker
}

// crudSpecNamespace is where the shared specs create resources, and
// crudSpecFullPage the most objects they seed to fill a page of a list.
const (
	crudSpecNamespace = "default"
	crudSpecFullPage  = 1000
)

// crudSpecEnv is what the groups of a generated kind's shared specs share: its
// table, the names its resources and their parents use, the fake store and the
// reconciler of the running spec, what the sample's references give, and the
// helpers that set resources up and reconcile them. describeCRUDKind builds
// it.
type crudSpecEnv[O conditionedObject, A any, R any, L any] struct {
	t   crudKindSpecs[O, A, R, L]
	ctx context.Context
	// key and otherKey name the resources, after base. A resource names
	// parentName: the CloudflareAccount accountName, or, for a zone's kind
	// (zoned), the Zone zoneName of the zone zoneID. otherAccountName and
	// otherZoneName are second ones, for claims made through another one.
	base                               string
	key, otherKey                      types.NamespacedName
	accountName, secretName, accountID string
	zoneName, zoneID                   string
	otherAccountName, otherZoneName    string
	zoned                              bool
	// parentName is what a resource names, parentID the ID its calls send
	// and parentField the spec field. otherParent is the second parent,
	// parentKind its kind, and cloudflareParent what it is in Cloudflare.
	parentName, parentID, parentField         string
	otherParent, parentKind, cloudflareParent string

	store *fakeCRUDStore[R]
	r     crudKindReconciler[O, A, R, L]
	// refs holds what the sample's references give, by their field, once
	// createParent has created the resources they reference.
	refs map[string]string

	// describeCRUDKind's helpers: create creates a resource that carries the
	// finalizer, get reads it and ready its Ready condition, reconcileIt
	// reconciles it, and synced creates it and the object it manages.
	create      func(at types.NamespacedName, annotations map[string]string) O
	get         func() O
	ready       func() metav1.Condition
	reconcileIt func() (ctrl.Result, error)
	synced      func(annotations map[string]string) string
	// stopManager stops the manager runManager started, if any; reset makes
	// it do nothing.
	stopManager func()
}

// newCRUDSpecEnv names the resources of t's shared specs.
func newCRUDSpecEnv[O conditionedObject, A any, R any, L any](t crudKindSpecs[O, A, R, L]) *crudSpecEnv[O, A, R, L] {
	base := "gen-" + strings.ToLower(t.kind.name)
	e := &crudSpecEnv[O, A, R, L]{
		t: t, ctx: context.Background(), base: base,
		key:         types.NamespacedName{Name: base, Namespace: crudSpecNamespace},
		otherKey:    types.NamespacedName{Name: base + "-other", Namespace: crudSpecNamespace},
		accountName: base + "-account", secretName: base + "-token", accountID: "acct-" + base,
		zoneName: base + "-zone", zoneID: "zone-" + base,
		otherAccountName: base + "-other-account", otherZoneName: base + "-other-zone",
		zoned: t.kind.zoneRef != nil,
	}
	e.parentName, e.parentID, e.parentField = e.accountName, e.accountID, "accountRef"
	e.otherParent, e.parentKind, e.cloudflareParent = e.otherAccountName, "CloudflareAccount", "Cloudflare account"
	if e.zoned {
		e.parentName, e.parentID, e.parentField = e.zoneName, e.zoneID, "zoneRef"
		e.otherParent, e.parentKind, e.cloudflareParent = e.otherZoneName, "Zone", "Cloudflare zone"
	}
	return e
}

// reset gives a spec a new fake store and a reconciler that calls it, no
// manager to stop, and forgets what the sample's references gave.
func (e *crudSpecEnv[O, A, R, L]) reset() {
	e.store = newFakeCRUDStore[R](e.t.pageSize, e.t.scope)
	e.r = e.t.newReconciler(k8sClient, func(string) (A, error) { return e.t.newFake(e.store), nil })
	e.stopManager = func() {}
	e.refs = map[string]string{}
	for _, ref := range e.t.references {
		e.refs[ref.field] = ""
	}
}

// matches reports whether current is what obj's spec asks for, as the kind
// compares them: by its hook, if it has one.
func (e *crudSpecEnv[O, A, R, L]) matches(obj O, current *R) bool {
	if m := e.t.kind.hooks.matches; m != nil {
		return m(obj, current, e.refs)
	}
	return e.t.kind.matches(obj, current, e.refs)
}

// seed stores an object with key, as Cloudflare would hold it, under id, or
// under its key for a kind whose objects their key identifies, and returns
// the ID it is stored under.
func (e *crudSpecEnv[O, A, R, L]) seed(id, key string) string {
	if e.t.kind.list == nil && e.t.kind.listAll == nil {
		id = key
	}
	e.store.objects[id] = e.t.seed(id, key, e.refs)
	return id
}

// createAccount creates the CloudflareAccount, ready or not, and its token.
func (e *crudSpecEnv[O, A, R, L]) createAccount(ready bool) {
	account := &cloudflarev1alpha1.CloudflareAccount{
		ObjectMeta: metav1.ObjectMeta{Name: e.accountName},
		Spec: cloudflarev1alpha1.CloudflareAccountSpec{
			AccountID: e.accountID,
			TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: e.secretName, Namespace: crudSpecNamespace,
				Key: "CF_API_TOKEN"},
		},
	}
	Expect(k8sClient.Create(e.ctx, account)).To(Succeed())
	if ready {
		account.Status.Conditions = []metav1.Condition{{
			Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Validated", LastTransitionTime: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(e.ctx, account)).To(Succeed())
	}
	Expect(k8sClient.Create(e.ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: e.secretName, Namespace: crudSpecNamespace},
		Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
	})).To(Succeed())
}

// createZone creates, at at, a Zone of the zone id, which uses the
// CloudflareAccount, ready or not.
func (e *crudSpecEnv[O, A, R, L]) createZone(at types.NamespacedName, id string, ready bool) {
	zone := &cloudflarev1alpha1.Zone{
		ObjectMeta: metav1.ObjectMeta{Name: at.Name, Namespace: at.Namespace},
		Spec: cloudflarev1alpha1.ZoneSpec{
			AccountRef: corev1.LocalObjectReference{Name: e.accountName},
			ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{
				Name: e.base + ".example.com",
			},
		},
	}
	Expect(k8sClient.Create(e.ctx, zone)).To(Succeed())
	if ready {
		zone.Status.CloudflareMetadata.ZoneID = id
		zone.Status.Conditions = []metav1.Condition{{
			Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Synced", LastTransitionTime: metav1.Now(),
		}}
		Expect(k8sClient.Status().Update(e.ctx, zone)).To(Succeed())
	}
}

// createReferenced creates a resource of the kind ref refers to, named name,
// which uses the CloudflareAccount account, ready or not, and returns the
// value a reference to it gives. The spec deletes it again.
func (e *crudSpecEnv[O, A, R, L]) createReferenced(ref crudRefSpec[O], name, account string, ready bool) string {
	build, ok := crudReferencedKinds[ref.kind]
	Expect(ok).To(BeTrue(), "crudReferencedKinds has no %s", ref.kind)
	obj, value := build(types.NamespacedName{Name: name, Namespace: crudSpecNamespace}, account)
	Expect(k8sClient.Create(e.ctx, obj)).To(Succeed())
	if ready {
		obj.SetConditions([]metav1.Condition{{
			Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Synced", LastTransitionTime: metav1.Now(),
		}})
		Expect(k8sClient.Status().Update(e.ctx, obj)).To(Succeed())
	}
	DeferCleanup(forceDelete, e.ctx, client.Object(obj), types.NamespacedName{Name: name, Namespace: crudSpecNamespace})
	return value
}

// createParent creates what a resource needs before it calls Cloudflare: its
// CloudflareAccount, ready when accountReady, with its token; for a zone's
// kind, its Zone, ready; and the resources the sample references, ready,
// whose values it records in refs.
func (e *crudSpecEnv[O, A, R, L]) createParent(accountReady bool) {
	e.createAccount(accountReady)
	if e.zoned {
		e.createZone(types.NamespacedName{Name: e.zoneName, Namespace: crudSpecNamespace}, e.zoneID, true)
	}
	for _, ref := range e.t.references {
		if ref.name != "" {
			e.refs[ref.field] = e.createReferenced(ref, ref.name, e.accountName, true)
		}
	}
}

// createOtherParent creates a second CloudflareAccount, or Zone for a zone's
// kind, for the same Cloudflare account or zone as the resource's (same), or
// for another one.
func (e *crudSpecEnv[O, A, R, L]) createOtherParent(same bool) {
	if e.zoned {
		id := "zone-elsewhere"
		if same {
			id = e.zoneID
		}
		e.createZone(types.NamespacedName{Name: e.otherZoneName, Namespace: crudSpecNamespace}, id, true)
		return
	}
	id := "acct-elsewhere"
	if same {
		id = e.accountID
	}
	Expect(k8sClient.Create(e.ctx, &cloudflarev1alpha1.CloudflareAccount{
		ObjectMeta: metav1.ObjectMeta{Name: e.otherAccountName},
		Spec: cloudflarev1alpha1.CloudflareAccountSpec{
			AccountID: id,
			TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: e.secretName, Namespace: crudSpecNamespace,
				Key: "CF_API_TOKEN"},
		},
	})).To(Succeed())
}

// reconcileStale reconciles the resource with a reconciler whose cache gives
// stale for it, as a manager's cache can before it has seen what the last
// reconcile wrote, and whose API reader is apiReader: the API server itself
// when nil.
func (e *crudSpecEnv[O, A, R, L]) reconcileStale(stale O, apiReader client.Reader) (ctrl.Result, error) {
	base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(err).NotTo(HaveOccurred())
	cache := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if key == e.key {
				reflect.ValueOf(obj).Elem().Set(reflect.ValueOf(stale.DeepCopyObject()).Elem())
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	r := e.t.newReconciler(cache, func(string) (A, error) { return e.t.newFake(e.store), nil }).crud()
	r.apiReader = k8sClient
	if apiReader != nil {
		r.apiReader = apiReader
	}
	return r.reconcile(e.ctx, reconcile.Request{NamespacedName: e.key})
}

// failGets gives the spec a reconciler whose reads of an object named name
// fail with err.
func (e *crudSpecEnv[O, A, R, L]) failGets(name string, err error) {
	base, clientErr := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(clientErr).NotTo(HaveOccurred())
	failing := interceptor.NewClient(base, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object,
			opts ...client.GetOption) error {
			if key.Name == name {
				return err
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	e.r = e.t.newReconciler(failing, func(string) (A, error) { return e.t.newFake(e.store), nil })
}

// failAccountLists gives the spec a reconciler whose lists of
// CloudflareAccounts fail with err.
func (e *crudSpecEnv[O, A, R, L]) failAccountLists(err error) {
	base, clientErr := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
	Expect(clientErr).NotTo(HaveOccurred())
	failing := interceptor.NewClient(base, interceptor.Funcs{
		List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
			if _, ok := list.(*cloudflarev1alpha1.CloudflareAccountList); ok {
				return err
			}
			return c.List(ctx, list, opts...)
		},
	})
	e.r = e.t.newReconciler(failing, func(string) (A, error) { return e.t.newFake(e.store), nil })
}

// runManager runs the kind's reconciler in a manager, on the spec's fake
// store, until the spec ends, so that its watches reconcile the resource.
func (e *crudSpecEnv[O, A, R, L]) runManager() {
	e.runManagerWithCache(cache.Options{})
}

// runManagerWithCache is runManager for a manager whose cache has opts.
func (e *crudSpecEnv[O, A, R, L]) runManagerWithCache(opts cache.Options) {
	mgr, err := manager.New(cfg, manager.Options{
		Controller: config.Controller{SkipNameValidation: new(true)},
		Metrics:    metricsserver.Options{BindAddress: "0"},
		Cache:      opts,
	})
	Expect(err).NotTo(HaveOccurred())
	store := e.store
	Expect(e.t.newReconciler(mgr.GetClient(), func(string) (A, error) { return e.t.newFake(store), nil }).
		SetupWithManager(mgr)).To(Succeed())
	ctx, stop := context.WithCancel(e.ctx)
	stopped := make(chan struct{})
	go func() {
		defer GinkgoRecover()
		defer close(stopped)
		Expect(mgr.Start(ctx)).To(Succeed())
	}()
	e.stopManager = func() {
		stop()
		Eventually(stopped).Should(BeClosed())
	}
}

// eventuallyReady waits until the resource reports Ready with reason.
func (e *crudSpecEnv[O, A, R, L]) eventuallyReady(reason string) {
	GinkgoHelper()
	Eventually(func(g Gomega) {
		obj := e.t.kind.newObject()
		g.Expect(k8sClient.Get(e.ctx, e.key, obj)).To(Succeed())
		cond := meta.FindStatusCondition(obj.GetConditions(), cloudflarev1alpha1.ConditionReady)
		g.Expect(cond).NotTo(BeNil())
		g.Expect(cond.Reason).To(Equal(reason), cond.Message)
	}).WithTimeout(10 * time.Second).Should(Succeed())
}

// describeCRUDZone runs the specs of a zone's kind: its resources wait for
// their Zone, delete their objects from the zone their status records, and
// leave them when the Zone is gone.
func describeCRUDZone[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	k, ctx, ns := e.t.kind, e.ctx, crudSpecNamespace
	key, zoneName, zoneID := e.key, e.zoneName, e.zoneID
	startDeletion := func() {
		Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
	}
	expectGone := func() {
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
	}

	Describe("its Zone", func() {
		It("is reconciled once its Zone is ready, which it watches", func() {
			e.createAccount(true)
			for _, ref := range e.t.references {
				if ref.name != "" {
					e.createReferenced(ref, ref.name, e.accountName, true)
				}
			}
			e.create(key, nil)
			e.runManager()
			e.eventuallyReady("ZoneNotFound")
			e.createZone(types.NamespacedName{Name: zoneName, Namespace: ns}, zoneID, true)
			e.eventuallyReady("Synced")
		})

		It("adopts a "+k.noun+" that a resource in another namespace claims through a Zone of the same name for "+
			"another zone", func() {
			e.createParent(true)
			elsewhere := e.base + "-elsewhere"
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere}})
			Expect(err == nil || apierrors.IsAlreadyExists(err)).To(BeTrue(), "%v", err)
			e.createZone(types.NamespacedName{Name: zoneName, Namespace: elsewhere}, "zone-elsewhere", true)
			DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.Zone{},
				types.NamespacedName{Name: zoneName, Namespace: elsewhere})
			claimant := types.NamespacedName{Name: e.base, Namespace: elsewhere}
			other := e.t.newResource(claimant, zoneName)
			Expect(k8sClient.Create(ctx, other)).To(Succeed())
			DeferCleanup(forceDelete, ctx, k.newObject(), claimant)
			other.SetLabels(map[string]string{k.claimLabel: e.seed("taken", k.key(other))})
			Expect(k8sClient.Update(ctx, other)).To(Succeed())
			e.create(key, map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
			_, err = e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.ready().Status).To(Equal(metav1.ConditionTrue), e.ready().Message)
			Expect(e.get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
			Expect(e.store.writes).To(BeZero())
		})

		It("waits for its Zone without calling Cloudflare", func() {
			e.createAccount(true)
			e.create(key, nil)
			result, err := e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.IsZero()).To(BeTrue(), "the Zone watch reconciles it once the Zone is ready")
			Expect(e.ready().Reason).To(Equal("ZoneNotFound"))
			Expect(e.ready().Message).To(ContainSubstring(zoneName))

			By("waiting while the Zone is not ready")
			e.createZone(types.NamespacedName{Name: zoneName, Namespace: ns}, zoneID, false)
			_, err = e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.ready().Reason).To(Equal("ZoneNotReady"))
			Expect(e.store.parentIDs).To(BeEmpty())
		})

		It("skips Cloudflare when its Zone is already gone", func() {
			id := e.synced(nil)
			forceDelete(ctx, &cloudflarev1alpha1.Zone{}, types.NamespacedName{Name: zoneName, Namespace: ns})
			calls := len(e.store.parentIDs)
			startDeletion()
			_, err := e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).To(HaveKey(id), "there are no credentials to delete it with")
			Expect(e.store.parentIDs).To(HaveLen(calls))
			expectGone()
		})

		It("deletes the "+k.noun+" from the zone its status records", func() {
			e.synced(nil)
			zone := &cloudflarev1alpha1.Zone{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: zoneName, Namespace: ns}, zone)).To(Succeed())
			zone.Status.CloudflareMetadata.ZoneID = "zone-moved"
			Expect(k8sClient.Status().Update(ctx, zone)).To(Succeed())
			startDeletion()
			_, err := e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.parentIDs[len(e.store.parentIDs)-1]).To(Equal(zoneID))
			Expect(e.store.objects).To(BeEmpty())
			expectGone()
		})

		It("keeps the finalizer when its Zone cannot be read", func() {
			e.synced(nil)
			e.failGets(zoneName, errors.New("zone unavailable"))
			startDeletion()
			_, err := e.reconcileIt()
			Expect(err).To(MatchError("zone unavailable"))
			Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(e.store.objects).To(HaveLen(1))
		})

		It("maps a Zone to the resources in its zone", func() {
			e.create(key, nil)
			zone := func(name, namespace string) client.Object {
				return &cloudflarev1alpha1.Zone{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}}
			}
			Expect(e.r.crud().resourcesForZone(ctx, zone(zoneName, ns))).To(
				ConsistOf(reconcile.Request{NamespacedName: key}))
			Expect(e.r.crud().resourcesForZone(ctx, zone(zoneName+"-other", ns))).To(BeEmpty())
			Expect(e.r.crud().resourcesForZone(ctx, zone(zoneName, "kube-system"))).To(BeEmpty())

			cancelled, cancel := context.WithCancel(ctx)
			cancel()
			Expect(e.r.crud().resourcesForZone(cancelled, zone(zoneName, ns))).To(BeNil(), "the list fails")
		})

		It("counts as a user of its Zone, which names the CloudflareAccount", func() {
			e.create(key, nil)
			deps, err := dependentsOf(ctx, k8sClient, ns, zoneName, zoneDependents)
			Expect(err).NotTo(HaveOccurred())
			Expect(deps).To(ConsistOf(k.name + " " + key.String()))
			Expect(slices.ContainsFunc(accountDependents, func(d dependentKind) bool { return d.kind == k.name })).
				To(BeFalse(), "it reaches its account through its Zone")
		})
	})
}

// describeCRUDAtOnce runs the specs of resources of the kind reconciled at once
// (--max-concurrent-reconciles): two that would find, adopt or create an object
// by the same key take turns (lockObjectKey).
func describeCRUDAtOnce[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	t, k, ctx := e.t, e.t.kind, e.ctx

	It("creates one "+k.noun+" when two resources with the same "+t.keyField+" reconcile at once, which the other "+
		"then finds taken", func() {
		e.createParent(true)
		obj, other := e.create(e.key, nil), e.create(e.otherKey, nil)
		Expect(k.key(other)).To(Equal(k.key(obj)))
		// A kind's hooks' fake makes what it keeps on its first use, so make it
		// before the reconciles share it.
		t.newFake(e.store)
		// The call that finds the object waits for the other resource's. Both
		// would find none if they could look at once.
		find := "list"
		if k.list == nil && k.listAll == nil {
			find = "get"
		}
		arrive, met := meeting(2, find, 500*time.Millisecond)
		e.store.arrive = arrive

		var wg sync.WaitGroup
		for _, at := range []types.NamespacedName{e.key, e.otherKey} {
			wg.Go(func() {
				defer GinkgoRecover()
				_, err := e.r.Reconcile(ctx, reconcile.Request{NamespacedName: at})
				Expect(err).NotTo(HaveOccurred())
			})
		}
		wg.Wait()
		Expect(met()).To(BeFalse(), "the resources looked for the "+k.noun+" one after the other")
		Expect(e.store.objects).To(HaveLen(1))
		Expect(e.store.sent).To(HaveLen(1), "one "+k.noun+" was created")

		// The one that went first created and claimed it; the other found it
		// claimed or, for a kind whose resources may share an object, an object
		// it may not adopt without the adoption annotation.
		conflict := k.conflictReason
		if k.sharedObjects {
			conflict = reasonAlreadyExists
		}
		reasons := make([]string, 0, 2)
		claims := map[string]string{}
		for _, at := range []types.NamespacedName{e.key, e.otherKey} {
			got := k.newObject()
			Expect(k8sClient.Get(ctx, at, got)).To(Succeed())
			cond := meta.FindStatusCondition(got.GetConditions(), cloudflarev1alpha1.ConditionReady)
			Expect(cond).NotTo(BeNil())
			reasons = append(reasons, cond.Reason)
			if id, ok := got.GetLabels()[k.claimLabel]; ok {
				claims[at.String()] = id
			}
			Expect(got.GetAnnotations()).NotTo(HaveKey(reconciler.CreatingAnnotation),
				"%s marked no "+k.noun+" as its own to create", at)
		}
		Expect(reasons).To(ConsistOf("Synced", conflict))
		Expect(claims).To(HaveLen(1), "one resource claims the "+k.noun)
		Expect(slices.Collect(maps.Values(claims))).To(ConsistOf(slices.Collect(maps.Keys(e.store.objects))))
		Expect(crudObjectLocks.held()).To(BeZero())
	})

	if k.sharedObjects {
		return
	}

	It("lets one resource adopt a "+k.noun+" when its manager's cache is behind the claim of another with the same "+
		t.keyField, func() {
		e.createParent(true)
		adoptOrCreate := map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdoptOrCreate}
		obj, other := e.create(e.key, adoptOrCreate), e.create(e.otherKey, adoptOrCreate)
		Expect(k.key(other)).To(Equal(k.key(obj)))
		t.newFake(e.store)

		// The cache learns of each change to the kind's resources late, so the
		// resource that goes second lists the claims before the cache holds
		// the first one's. From the cache, it would find the object unclaimed
		// and adopt it: deleting either resource would then take the object
		// from the other.
		e.runManagerWithCache(cache.Options{ByObject: map[client.Object]cache.ByObject{
			k.newObject(): {Transform: func(event any) (any, error) {
				time.Sleep(150 * time.Millisecond)
				return event, nil
			}},
		}})

		keys := []types.NamespacedName{e.key, e.otherKey}
		claims := func() map[string]string {
			claimed := map[string]string{}
			for _, at := range keys {
				got := k.newObject()
				Expect(k8sClient.Get(ctx, at, got)).To(Succeed())
				if id, ok := got.GetLabels()[k.claimLabel]; ok {
					claimed[at.String()] = id
				}
			}
			return claimed
		}
		Eventually(func(g Gomega) {
			reasons := make([]string, 0, len(keys))
			for _, at := range keys {
				got := k.newObject()
				g.Expect(k8sClient.Get(ctx, at, got)).To(Succeed())
				cond := meta.FindStatusCondition(got.GetConditions(), cloudflarev1alpha1.ConditionReady)
				g.Expect(cond).NotTo(BeNil())
				reasons = append(reasons, cond.Reason)
			}
			g.Expect(reasons).To(ConsistOf("Synced", k.conflictReason))
		}).WithTimeout(10 * time.Second).Should(Succeed())
		// A claim made on a late cache would come after the first: hold the
		// count rather than pass the moment it is reached.
		Consistently(claims).WithTimeout(2*time.Second).Should(HaveLen(1), "one resource claims the "+k.noun)
		Expect(e.store.objects).To(HaveLen(1))
		Expect(e.store.sent).To(HaveLen(1), "one "+k.noun+" was created")
	})
}

// describeCRUDHandOff runs the specs of a rename: a resource that is deleted
// hands its object to the resource in its namespace that describes the same
// one, and deletes it when there is none.
func describeCRUDHandOff[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	t, k, ctx := e.t, e.t.kind, e.ctx
	key, otherKey := e.key, e.otherKey

	// getAt reads the resource at at, and gone reports whether it is deleted.
	getAt := func(at types.NamespacedName) O {
		GinkgoHelper()
		obj := k.newObject()
		Expect(k8sClient.Get(ctx, at, obj)).To(Succeed())
		return obj
	}
	gone := func(at types.NamespacedName) bool {
		return apierrors.IsNotFound(k8sClient.Get(ctx, at, k.newObject()))
	}
	reconcileAt := func(at types.NamespacedName) {
		GinkgoHelper()
		_, err := e.r.Reconcile(ctx, reconcile.Request{NamespacedName: at})
		Expect(err).NotTo(HaveOccurred())
	}
	readyAt := func(at types.NamespacedName) metav1.Condition {
		GinkgoHelper()
		cond := meta.FindStatusCondition(getAt(at).GetConditions(), cloudflarev1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil())
		return *cond
	}
	// collectGarbage deletes what a kind's hooks made for a resource that is
	// gone, as the garbage collector does: envtest runs none.
	collectGarbage := func() {
		GinkgoHelper()
		secrets := &corev1.SecretList{}
		Expect(k8sClient.List(ctx, secrets, client.InNamespace(crudSpecNamespace))).To(Succeed())
		for i := range secrets.Items {
			for _, owner := range secrets.Items[i].OwnerReferences {
				if gone(types.NamespacedName{Name: owner.Name, Namespace: crudSpecNamespace}) {
					Expect(k8sClient.Delete(ctx, &secrets.Items[i])).To(Succeed())
				}
			}
		}
	}
	// deleteIt deletes the resource at at and reconciles its deletion.
	deleteIt := func(at types.NamespacedName) {
		GinkgoHelper()
		Expect(k8sClient.Delete(ctx, getAt(at))).To(Succeed())
		reconcileAt(at)
		Expect(gone(at)).To(BeTrue(), "the finalizer is removed")
		collectGarbage()
	}
	// rename creates, at otherKey, a resource with the spec of the one at
	// key, as renaming that one does, after edit, if any, and reconciles it.
	rename := func(edit func(O)) O {
		GinkgoHelper()
		renamed := t.newResource(otherKey, e.parentName)
		renamed.SetFinalizers([]string{reconciler.Finalizer})
		if edit != nil {
			edit(renamed)
		}
		Expect(k8sClient.Create(ctx, renamed)).To(Succeed())
		return renamed
	}
	// keyEdit changes the field a resource adopts an object by.
	keyEdit := func() func(O) {
		GinkgoHelper()
		for _, edit := range slices.Concat(t.changes, t.immutable) {
			if edit.field == t.keyField {
				return edit.edit
			}
		}
		Fail("the table has no edit of " + t.keyField)
		return nil
	}
	// expectDeleted deletes the resource at key, and expects it to delete its
	// object and to leave the resource at otherKey without a claim to it.
	expectDeleted := func(id string) {
		GinkgoHelper()
		deleteIt(key)
		Expect(e.store.objects).NotTo(HaveKey(id), "the "+k.noun+" is deleted")
		if !gone(otherKey) {
			Expect(getAt(otherKey).GetLabels()[k.claimLabel]).NotTo(Equal(id))
		}
	}

	// setGracePeriod sets the rename grace period for one spec.
	setGracePeriod := func(period time.Duration) {
		GinkgoHelper()
		Expect(reconciler.SetRenameGracePeriod(period)).To(Succeed())
		DeferCleanup(reconciler.SetRenameGracePeriod, time.Duration(0))
	}

	if k.sharedObjects {
		It("hands its "+k.noun+" to no other resource with the same "+t.keyField+", which may name it as it is",
			func() {
				id := e.synced(nil)
				rename(nil)
				expectDeleted(id)
			})

		It("deletes its "+k.noun+" at once with a rename grace period, since no resource takes it over", func() {
			setGracePeriod(time.Minute)
			expectDeleted(e.synced(nil))
		})
		return
	}

	Describe("a rename", func() {
		It("hands its "+k.noun+" to the resource that replaces it, with nothing written to Cloudflare", func() {
			recorder := events.NewFakeRecorder(20)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			id := e.synced(nil)
			rename(nil)
			reconcileAt(otherKey)
			Expect(readyAt(otherKey).Reason).To(Equal(k.conflictReason))
			Expect(e.r.crud().resourcesInConflict(ctx, e.get())).To(ConsistOf(reconcile.Request{NamespacedName: otherKey}),
				"a deletion reconciles the resources that report "+k.conflictReason+", and no other")
			writes, sent, before := e.store.writes, len(e.store.sent), corrections(k.name)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}

			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id), "the "+k.noun+" is kept")
			renamed := getAt(otherKey)
			Expect(renamed.GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			Expect(renamed.GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			handedOff := fmt.Sprintf("Normal HandedOff %s %s handed %s %s to %s %s", k.name, key, k.noun, id, k.name,
				otherKey)
			Expect(recorder.Events).To(Receive(Equal(handedOff)), "on the resource that is deleted")
			Expect(recorder.Events).To(Receive(Equal(handedOff)), "on the one that replaces it")

			By("finding the " + k.noun + " as its own")
			reconcileAt(otherKey)
			Expect(readyAt(otherKey).Status).To(Equal(metav1.ConditionTrue), readyAt(otherKey).Message)
			Expect(k.statusID(getAt(otherKey))).To(Equal(id))
			Expect(e.store.writes).To(Equal(writes), "no delete, and no create")
			Expect(e.store.sent).To(HaveLen(sent))
			Expect(corrections(k.name)).To(Equal(before), "a hand-off corrects nothing")

			By("deleting the " + k.noun + " with the resource that took it, as one kflare created")
			deleteIt(otherKey)
			Expect(e.store.objects).To(BeEmpty())
		})

		It("hands on a "+k.noun+" it adopted as an adopted one, which is kept", func() {
			e.createParent(true)
			obj := e.create(key, map[string]string{
				reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
			id := e.seed("existing", k.key(obj))
			reconcileAt(key)
			rename(nil)

			deleteIt(key)
			Expect(getAt(otherKey).GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
			reconcileAt(otherKey)
			Expect(k.statusID(getAt(otherKey))).To(Equal(id))
			deleteIt(otherKey)
			Expect(e.store.objects).To(HaveKey(id), "an adopted "+k.noun+" outlives the resource")
			Expect(e.store.writes).To(BeZero())
		})

		It("hands on a "+k.noun+" it created as a created one, whatever the resource that takes it said", func() {
			id := e.synced(nil)
			rename(func(renamed O) {
				renamed.SetAnnotations(map[string]string{reconciler.AdoptedAnnotation: "true",
					reconciler.CreatingAnnotation: k.key(renamed)})
			})
			deleteIt(key)
			Expect(getAt(otherKey).GetAnnotations()).NotTo(Or(HaveKey(reconciler.AdoptedAnnotation),
				HaveKey(reconciler.CreatingAnnotation)))
			reconcileAt(otherKey)
			deleteIt(otherKey)
			Expect(e.store.objects).NotTo(HaveKey(id))
		})

		for _, policy := range []string{reconciler.DeletionPolicyDelete, reconciler.DeletionPolicyRetain} {
			It("hands its "+k.noun+" on with the "+policy+" policy too", func() {
				id := e.synced(map[string]string{reconciler.DeletionPolicyAnnotation: policy})
				rename(nil)
				writes := e.store.writes
				deleteIt(key)
				Expect(e.store.objects).To(HaveKey(id))
				Expect(e.store.writes).To(Equal(writes))
				reconcileAt(otherKey)
				Expect(readyAt(otherKey).Status).To(Equal(metav1.ConditionTrue), readyAt(otherKey).Message)
				Expect(k.statusID(getAt(otherKey))).To(Equal(id))
			})
		}

		It("hands on the "+k.noun+" its claim names when no status recorded it", func() {
			id := e.synced(nil)
			Expect(k8sClient.Status().Update(ctx, clearedStatus(k, e.get()))).To(Succeed())
			rename(nil)
			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id))
			Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
		})

		It("hands its "+k.noun+" to a resource that names another "+e.parentKind+" for the same "+e.cloudflareParent,
			func() {
				id := e.synced(nil)
				e.createOtherParent(true)
				rename(func(renamed O) {
					reflect.ValueOf(renamed).Elem().Set(reflect.ValueOf(t.newResource(otherKey, e.otherParent)).Elem())
					renamed.SetFinalizers([]string{reconciler.Finalizer})
				})
				deleteIt(key)
				Expect(e.store.objects).To(HaveKey(id))
				Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			})

		It("makes a hand-off again that stopped after the claim was written", func() {
			id := e.synced(nil)
			rename(func(renamed O) { renamed.SetLabels(map[string]string{k.claimLabel: id}) })
			writes := e.store.writes
			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id))
			Expect(e.store.writes).To(Equal(writes))
			reconcileAt(otherKey)
			Expect(readyAt(otherKey).Status).To(Equal(metav1.ConditionTrue), readyAt(otherKey).Message)
		})

		It("hands its "+k.noun+" to a resource whose status already records it", func() {
			id := e.synced(nil)
			renamed := rename(func(renamed O) { renamed.SetLabels(map[string]string{k.claimLabel: id}) })
			object := e.store.objects[id]
			k.observe(renamed, &object)
			Expect(k8sClient.Status().Update(ctx, renamed)).To(Succeed())
			Expect(k.statusID(getAt(otherKey))).To(Equal(id))
			writes := e.store.writes
			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id))
			Expect(e.store.writes).To(Equal(writes))
		})

		It("hands its "+k.noun+" to a paused resource too, which calls Cloudflare for nothing until it is unpaused",
			func() {
				id := e.synced(nil)
				rename(func(renamed O) {
					renamed.SetAnnotations(map[string]string{reconciler.PausedAnnotation: "true"})
				})
				calls := len(e.store.parentIDs)
				deleteIt(key)
				reconcileAt(otherKey)
				Expect(e.store.objects).To(HaveKey(id))
				Expect(e.store.parentIDs).To(HaveLen(calls))
				Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			})

		It("keeps its finalizer when its "+e.parentKind+" cannot be read, with the retain policy too", func() {
			id := e.synced(map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain})
			if e.zoned {
				// Without the zone its status records, only the Zone names it.
				Expect(k8sClient.Status().Update(ctx, clearedStatus(k, e.get()))).To(Succeed())
			}
			rename(nil)
			e.failGets(e.parentName, errors.New("parent unavailable"))
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			_, err := e.reconcileIt()
			Expect(err).To(MatchError("parent unavailable"))
			Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(e.store.objects).To(HaveKey(id))
			Expect(getAt(otherKey).GetLabels()).NotTo(HaveKey(k.claimLabel))
		})

		It("hands its "+k.noun+" to the oldest of several, and the others report "+k.conflictReason, func() {
			id := e.synced(nil)
			// The older one's name sorts last. Creation times have a second's
			// precision.
			older := rename(nil)
			time.Sleep(1100 * time.Millisecond)
			newerKey := types.NamespacedName{Name: e.base + "-a-newer", Namespace: crudSpecNamespace}
			newer := t.newResource(newerKey, e.parentName)
			newer.SetFinalizers([]string{reconciler.Finalizer})
			Expect(k8sClient.Create(ctx, newer)).To(Succeed())
			DeferCleanup(forceDelete, ctx, client.Object(k.newObject()), newerKey)
			Expect(newer.GetName() < older.GetName()).To(BeTrue())

			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id))
			Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			Expect(getAt(newerKey).GetLabels()).NotTo(HaveKey(k.claimLabel))
			reconcileAt(newerKey)
			Expect(readyAt(newerKey).Reason).To(Equal(k.conflictReason))
			Expect(readyAt(newerKey).Message).To(ContainSubstring(otherKey.String()))
		})

		It("keeps its "+k.noun+", its claim and its finalizer when the hand-off cannot be written", func() {
			id := e.synced(nil)
			rename(nil)
			base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := interceptor.NewClient(base, interceptor.Funcs{
				Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch,
					opts ...client.PatchOption) error {
					if client.ObjectKeyFromObject(obj) == otherKey {
						return errors.New("patch refused")
					}
					return c.Patch(ctx, obj, patch, opts...)
				},
			})
			e.r = t.newReconciler(failing, func(string) (A, error) { return t.newFake(e.store), nil })
			writes := e.store.writes
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			_, err = e.reconcileIt()
			Expect(err).To(MatchError("patch refused"))
			Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(e.store.objects).To(HaveKey(id))
			Expect(e.store.writes).To(Equal(writes))
		})

		It("returns a failed list of the resources that could replace it for back-off", func() {
			id := e.synced(nil)
			base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := interceptor.NewClient(base, interceptor.Funcs{
				List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
					if reflect.TypeOf(list) == reflect.TypeOf(k.newList()) {
						return errors.New("list unavailable")
					}
					return c.List(ctx, list, opts...)
				},
			})
			e.r = t.newReconciler(failing, func(string) (A, error) { return t.newFake(e.store), nil })
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			_, err = e.reconcileIt()
			Expect(err).To(MatchError("list unavailable"))
			Expect(e.store.objects).To(HaveKey(id))
		})

		It("returns a failed read of its "+e.parentKind+" for back-off, when another resource could replace it",
			func() {
				id := e.synced(nil)
				e.createOtherParent(true)
				rename(func(renamed O) {
					reflect.ValueOf(renamed).Elem().Set(reflect.ValueOf(t.newResource(otherKey, e.otherParent)).Elem())
					renamed.SetFinalizers([]string{reconciler.Finalizer})
				})
				e.failGets(e.otherParent, errors.New("parent unavailable"))
				Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
				_, err := e.reconcileIt()
				Expect(err).To(MatchError("parent unavailable"))
				Expect(e.store.objects).To(HaveKey(id))
				Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			})

		It("is reconciled at once when the resource whose "+k.noun+" it waits for is deleted, which it watches",
			func() {
				id := e.synced(nil)
				rename(nil)
				reconcileAt(otherKey)
				Expect(readyAt(otherKey).Reason).To(Equal(k.conflictReason))
				writes := e.store.writes
				e.runManager()
				Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
				Eventually(func(g Gomega) {
					g.Expect(gone(key)).To(BeTrue())
					// What the garbage collector does once the resource is gone.
					secrets := &corev1.SecretList{}
					g.Expect(k8sClient.List(ctx, secrets, client.InNamespace(crudSpecNamespace))).To(Succeed())
					for i := range secrets.Items {
						if owners := secrets.Items[i].OwnerReferences; len(owners) > 0 && owners[0].Name == key.Name {
							g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &secrets.Items[i]))).To(Succeed())
						}
					}
					renamed := k.newObject()
					g.Expect(k8sClient.Get(ctx, otherKey, renamed)).To(Succeed())
					g.Expect(meta.IsStatusConditionTrue(renamed.GetConditions(), cloudflarev1alpha1.ConditionReady)).
						To(BeTrue())
					g.Expect(k.statusID(renamed)).To(Equal(id))
				}).WithTimeout(10*time.Second).Should(Succeed(), "well before its retry, a minute later")
				Expect(e.store.writes).To(Equal(writes), "no delete, and no create")
			})
	})

	Describe("a rename that deletes first, as Argo CD prunes before it applies", func() {
		// awaited maps the creation of created to the resources it has
		// reconciled.
		awaited := func(created O) []reconcile.Request {
			return e.r.crud().resourcesBeingDeleted(ctx, created)
		}

		It("keeps its "+k.noun+" for the rename grace period, and hands it to the resource that replaces it", func() {
			setGracePeriod(time.Minute)
			recorder := events.NewFakeRecorder(20)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			id := e.synced(nil)
			writes, sent := e.store.writes, len(e.store.sent)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}

			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			result, err := e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(And(BeNumerically(">", 50*time.Second), BeNumerically("<=", time.Minute)),
				"what is left of the grace period, counted from the deletion")
			Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(e.store.objects).To(HaveKey(id), "the "+k.noun+" is kept")
			Expect(recorder.Events).To(Receive(Equal(fmt.Sprintf("Normal AwaitingSuccessor %s %s keeps %s %s for 1m0s "+
				"after its deletion, for a resource that replaces it", k.name, key, k.noun, id))))

			renamed := rename(nil)
			Expect(awaited(renamed)).To(ConsistOf(reconcile.Request{NamespacedName: key}),
				"a creation reconciles the resources that are being deleted")
			reconcileAt(key)
			Expect(gone(key)).To(BeTrue(), "the finalizer is removed")
			collectGarbage()
			Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			reconcileAt(otherKey)
			Expect(readyAt(otherKey).Status).To(Equal(metav1.ConditionTrue), readyAt(otherKey).Message)
			Expect(k.statusID(getAt(otherKey))).To(Equal(id))
			Expect(e.store.writes).To(Equal(writes), "no delete, and no create")
			Expect(e.store.sent).To(HaveLen(sent))
		})

		It("deletes its "+k.noun+" once the rename grace period is over, when no resource replaced it", func() {
			// A deletion is at least this old when it is reconciled.
			setGracePeriod(time.Nanosecond)
			expectDeleted(e.synced(nil))
		})

		It("keeps a retained "+k.noun+" without waiting for the rename grace period", func() {
			setGracePeriod(time.Minute)
			id := e.synced(map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain})
			deleteIt(key)
			Expect(e.store.objects).To(HaveKey(id))
		})

		It("has a creation reconcile only resources that are being deleted, and only within the rename grace period",
			func() {
				setGracePeriod(time.Minute)
				e.synced(nil)
				renamed := rename(nil)
				Expect(awaited(renamed)).To(BeEmpty(), "no resource is being deleted")
				Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
				Expect(awaited(renamed)).To(ConsistOf(reconcile.Request{NamespacedName: key}))
				setGracePeriod(time.Nanosecond)
				Expect(awaited(renamed)).To(BeEmpty(), "a resource older than the grace period ends no wait")
			})

		It("is reconciled at once when the resource that replaces it is created, which it watches", func() {
			setGracePeriod(time.Minute)
			recorder := events.NewFakeRecorder(20)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			id := e.synced(nil)
			writes := e.store.writes
			e.runManager()
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			Eventually(recorder.Events).WithTimeout(10*time.Second).Should(Receive(ContainSubstring("AwaitingSuccessor")),
				"the manager reconciled the deletion, and waits")
			rename(nil)
			Eventually(func(g Gomega) {
				g.Expect(gone(key)).To(BeTrue())
				// What the garbage collector does once the resource is gone.
				secrets := &corev1.SecretList{}
				g.Expect(k8sClient.List(ctx, secrets, client.InNamespace(crudSpecNamespace))).To(Succeed())
				for i := range secrets.Items {
					if owners := secrets.Items[i].OwnerReferences; len(owners) > 0 && owners[0].Name == key.Name {
						g.Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &secrets.Items[i]))).To(Succeed())
					}
				}
				renamed := k.newObject()
				g.Expect(k8sClient.Get(ctx, otherKey, renamed)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(renamed.GetConditions(), cloudflarev1alpha1.ConditionReady)).
					To(BeTrue())
				g.Expect(k.statusID(renamed)).To(Equal(id))
			}).WithTimeout(10*time.Second).Should(Succeed(), "well before the grace period is over, a minute later")
			Expect(e.store.writes).To(Equal(writes), "no delete, and no create")
		})
	})

	Describe("no rename", func() {
		It("deletes its "+k.noun+" though a resource in another namespace has the same "+t.keyField, func() {
			id := e.synced(nil)
			elsewhere := types.NamespacedName{Name: otherKey.Name, Namespace: "handoff-elsewhere"}
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere.Namespace}})
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
			Expect(k8sClient.Create(ctx, t.newResource(elsewhere, e.parentName))).To(Succeed())
			DeferCleanup(forceDelete, ctx, client.Object(k.newObject()), elsewhere)
			expectDeleted(id)
			Expect(getAt(elsewhere).GetLabels()).NotTo(HaveKey(k.claimLabel))
		})

		if !e.zoned {
			It("deletes no "+k.noun+" another resource claims when a resource in another namespace, whose status "+
				"records none, names it by its claim label", func() {
				id := e.synced(nil)
				elsewhere := types.NamespacedName{Name: otherKey.Name, Namespace: "claim-elsewhere"}
				err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere.Namespace}})
				Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
				named := t.newResource(elsewhere, e.parentName)
				named.SetFinalizers([]string{reconciler.Finalizer})
				named.SetLabels(map[string]string{k.claimLabel: id})
				Expect(k8sClient.Create(ctx, named)).To(Succeed())
				DeferCleanup(forceDelete, ctx, client.Object(k.newObject()), elsewhere)
				recorder := events.NewFakeRecorder(10)
				SetEventRecorder(recorder)
				DeferCleanup(func() { SetEventRecorder(nil) })

				Expect(k8sClient.Delete(ctx, getAt(elsewhere))).To(Succeed())
				reconcileAt(elsewhere)
				Expect(gone(elsewhere)).To(BeTrue(), "its deletion goes through")
				Expect(e.store.objects).To(HaveKey(id), "the object of the resource that claims it stays")
				Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+k.conflictReason),
					ContainSubstring(key.String()))))
				Expect(getAt(key).GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
			})

			It("deletes its "+k.noun+", which its status records, though a resource in another namespace names it by "+
				"its claim label", func() {
				id := e.synced(nil)
				elsewhere := types.NamespacedName{Name: otherKey.Name, Namespace: "claim-elsewhere"}
				err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere.Namespace}})
				Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
				named := t.newResource(elsewhere, e.parentName)
				named.SetLabels(map[string]string{k.claimLabel: id})
				Expect(k8sClient.Create(ctx, named)).To(Succeed())
				DeferCleanup(forceDelete, ctx, client.Object(k.newObject()), elsewhere)
				expectDeleted(id)
			})
		}

		It("creates its "+k.noun+" at once when the resource in another namespace that managed one with its "+
			t.keyField+" is deleted, which it watches", func() {
			e.synced(nil)
			elsewhere := types.NamespacedName{Name: otherKey.Name, Namespace: "handoff-elsewhere"}
			err := k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: elsewhere.Namespace}})
			Expect(client.IgnoreAlreadyExists(err)).To(Succeed())
			if e.zoned {
				zoneAt := types.NamespacedName{Name: e.zoneName, Namespace: elsewhere.Namespace}
				e.createZone(zoneAt, e.zoneID, true)
				DeferCleanup(forceDelete, ctx, client.Object(&cloudflarev1alpha1.Zone{}), zoneAt)
			}
			waiting := t.newResource(elsewhere, e.parentName)
			waiting.SetFinalizers([]string{reconciler.Finalizer})
			// What it references is in the other namespace.
			for _, ref := range t.references {
				if !ref.optional {
					Skip("its " + ref.field + " names a resource of the other namespace")
				}
				ref.set(waiting, "")
			}
			Expect(k8sClient.Create(ctx, waiting)).To(Succeed())
			DeferCleanup(func() {
				forceDelete(ctx, k.newObject(), elsewhere)
				Expect(k8sClient.DeleteAllOf(ctx, &corev1.Secret{}, client.InNamespace(elsewhere.Namespace))).To(Succeed())
			})
			reconcileAt(elsewhere)
			Expect(readyAt(elsewhere).Reason).To(Equal(k.conflictReason))

			// The manager reconciles every resource as it starts: wait for that
			// reconcile, which reports the conflict again, so that only the
			// deletion can bring the next one before the retry.
			waiting = getAt(elsewhere)
			waiting.SetConditions(nil)
			Expect(k8sClient.Status().Update(ctx, waiting)).To(Succeed())
			e.runManager()
			Eventually(func(g Gomega) {
				got := k.newObject()
				g.Expect(k8sClient.Get(ctx, elsewhere, got)).To(Succeed())
				ready := meta.FindStatusCondition(got.GetConditions(), cloudflarev1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.Reason).To(Equal(k.conflictReason))
			}).WithTimeout(10 * time.Second).Should(Succeed())
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(gone(key)).To(BeTrue())
				got := k.newObject()
				g.Expect(k8sClient.Get(ctx, elsewhere, got)).To(Succeed())
				g.Expect(meta.IsStatusConditionTrue(got.GetConditions(), cloudflarev1alpha1.ConditionReady)).To(BeTrue())
				g.Expect(got.GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			}).WithTimeout(10*time.Second).Should(Succeed(), "well before its retry, a minute later")
			Expect(e.store.objects).To(HaveLen(1), "the first one's is deleted, and its own created")
		})

		It("deletes its "+k.noun+" though another resource is there, with another "+t.keyField, func() {
			id := e.synced(nil)
			rename(keyEdit())
			expectDeleted(id)
		})

		It("deletes its "+k.noun+" when the resource with the same "+t.keyField+" is being deleted too", func() {
			id := e.synced(nil)
			Expect(k8sClient.Delete(ctx, rename(nil))).To(Succeed())
			expectDeleted(id)
		})

		It("deletes its "+k.noun+" when the resource with the same "+t.keyField+" claims another", func() {
			id := e.synced(nil)
			rename(func(renamed O) { renamed.SetLabels(map[string]string{k.claimLabel: "another"}) })
			expectDeleted(id)
			Expect(getAt(otherKey).GetLabels()).To(HaveKeyWithValue(k.claimLabel, "another"))
		})

		It("deletes its "+k.noun+" when the status of the resource with the same "+t.keyField+" records another",
			func() {
				id := e.synced(nil)
				renamed := rename(nil)
				another := t.seed("another", k.key(renamed)+"-other", e.refs)
				k.observe(renamed, &another)
				Expect(k8sClient.Status().Update(ctx, renamed)).To(Succeed())
				if k.statusID(getAt(otherKey)) == id {
					Skip("the " + k.noun + "'s " + t.keyField + " is its ID: status cannot record another")
				}
				expectDeleted(id)
			})

		It("deletes its "+k.noun+" when the resource with the same "+t.keyField+" is in another "+e.cloudflareParent,
			func() {
				id := e.synced(nil)
				e.createOtherParent(false)
				rename(func(renamed O) {
					reflect.ValueOf(renamed).Elem().Set(reflect.ValueOf(t.newResource(otherKey, e.otherParent)).Elem())
				})
				expectDeleted(id)
			})

		if move := t.elsewhere; move != nil {
			It("deletes its "+k.noun+" when the resource with the same "+t.keyField+" is there after "+move.what,
				func() {
					id := e.synced(nil)
					rename(move.edit)
					expectDeleted(id)
				})
		}

		It("hands nothing on once its "+e.parentKind+" is gone, though the other resource names it too", func() {
			e.synced(nil)
			if e.zoned {
				// Without the zone its status records, only the Zone names it.
				Expect(k8sClient.Status().Update(ctx, clearedStatus(k, e.get()))).To(Succeed())
			}
			rename(nil)
			forceDelete(ctx, &cloudflarev1alpha1.Zone{},
				types.NamespacedName{Name: e.zoneName, Namespace: crudSpecNamespace})
			forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: e.accountName})
			Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
			// Its deletion ends as it does without the other resource: a zone's
			// kind leaves its object, and an account's has no token to delete with.
			_, err := e.reconcileIt()
			if e.zoned {
				Expect(err).NotTo(HaveOccurred())
				Expect(gone(key)).To(BeTrue())
			} else {
				Expect(err).To(HaveOccurred())
				Expect(apierrors.IsNotFound(err)).To(BeFalse(), "the missing account is no failed read")
			}
			Expect(getAt(otherKey).GetLabels()).NotTo(HaveKey(k.claimLabel))
		})
	})
}

// describeCRUDClaimLabel runs the specs of a deletion whose object only the
// resource's claim label names, which whoever may edit the resource may write
// (#232): the object goes only if it is the one the spec describes.
func describeCRUDClaimLabel[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	t, k, ctx, ns := e.t, e.t.kind, e.ctx, crudSpecNamespace
	key, accountName, parentName, parentID := e.key, e.accountName, e.parentName, e.parentID
	byKey := k.list == nil && k.listAll == nil

	// deleteWithoutStatus deletes the resource whose status records nothing,
	// and returns the Events of the deletion.
	deleteWithoutStatus := func() *events.FakeRecorder {
		Expect(k8sClient.Status().Update(ctx, clearedStatus(k, e.get()))).To(Succeed())
		recorder := events.NewFakeRecorder(10)
		SetEventRecorder(recorder)
		DeferCleanup(func() { SetEventRecorder(nil) })
		Expect(k8sClient.Delete(ctx, e.get())).To(Succeed())
		return recorder
	}
	expectGone := func() {
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
	}

	Describe("deletion by its claim label alone", func() {
		It("keeps a "+k.noun+" of another "+t.keyField+" that only its claim label names, which no resource "+
			"claims, with a Warning Event", func() {
			e.createParent(true)
			obj := t.newResource(key, parentName)
			victim := e.seed("victim", "victim-"+k.key(obj))
			before := e.store.objects[victim]
			obj.SetLabels(map[string]string{k.claimLabel: victim})
			obj.SetFinalizers([]string{reconciler.Finalizer})
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			recorder := deleteWithoutStatus()
			_, err := e.reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.writes).To(BeZero(), "a claim label deleted an object the spec does not describe")
			Expect(e.store.objects[victim]).To(Equal(before))
			expectGone()
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+k.conflictReason),
				ContainSubstring(fmt.Sprintf("%s %s, which only the claim label of this %s names", k.noun, victim,
					k.name)), ContainSubstring("stays in Cloudflare"))))
		})

		for _, ref := range t.references {
			if ref.name == "" {
				continue
			}
			It("keeps the "+k.noun+" its claim names when its "+ref.kind+" is gone, with a Warning Event", func() {
				id := e.synced(nil)
				referenced, _ := crudReferencedKinds[ref.kind](types.NamespacedName{Name: ref.name, Namespace: ns},
					accountName)
				forceDelete(ctx, referenced, client.ObjectKeyFromObject(referenced))
				recorder := deleteWithoutStatus()
				_, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveKey(id), "without its "+ref.kind+", the spec describes no object")
				expectGone()
				Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+ref.kind+"NotFound"),
					ContainSubstring("stays in Cloudflare"))))
			})
		}

		It("keeps the finalizer when finding the "+k.noun+" its claim names fails, so deletion is retried", func() {
			e.synced(nil)
			if byKey {
				e.store.getErr = errors.New("unavailable")
			} else {
				e.store.listErr = errors.New("unavailable")
			}
			deleteWithoutStatus()
			_, err := e.reconcileIt()
			Expect(err).To(MatchError("unavailable"))
			Expect(e.get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			Expect(e.store.objects).To(HaveLen(1))
		})

		if !byKey {
			It("finishes when the list that finds the "+k.noun+" its claim names reports its "+e.cloudflareParent+
				" gone", func() {
				e.synced(nil)
				e.store.listErr = fakeCRUDNotFound(http.MethodGet, parentID, "")
				deleteWithoutStatus()
				_, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveLen(1), "a list that found nothing deletes nothing")
				expectGone()
			})
		}
	})
}

// describeCRUDReferences runs the specs of a kind's references to resources of
// other kinds: a resource waits for each, sends what it gives, follows it to
// another resource or, unset, sends nothing.
func describeCRUDReferences[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	t, k, ctx, ns := e.t, e.t.kind, e.ctx, crudSpecNamespace
	key, base, accountName, otherAccountName, parentName := e.key, e.base, e.accountName, e.otherAccountName, e.parentName

	Describe("its references", func() {
		It("references what its entry says", func() {
			kinds, entry := make([]string, 0, len(k.references)), make([]string, 0, len(t.references))
			for _, ref := range k.references {
				kinds = append(kinds, ref.field+" "+ref.kind)
			}
			for _, ref := range t.references {
				entry = append(entry, ref.field+" "+ref.kind)
			}
			Expect(kinds).To(Equal(entry))
		})

		for i, ref := range t.references {
			// target is a resource of the kind ref refers to, other than the
			// sample's.
			target := base + "-" + strings.ToLower(ref.kind)

			// createReferencing creates the resource with ref naming target.
			createReferencing := func() {
				obj := t.newResource(key, parentName)
				obj.SetFinalizers([]string{reconciler.Finalizer})
				ref.set(obj, target)
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			}

			It("waits for the "+ref.kind+" its "+ref.field+" names, without calling Cloudflare", func() {
				e.createParent(true)
				createReferencing()
				result, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue(), "the "+ref.kind+" watch reconciles it once it is ready")
				Expect(e.ready().Reason).To(Equal(ref.kind + "NotFound"))
				Expect(e.ready().Message).To(ContainSubstring(target))

				By("waiting while the " + ref.kind + " is not ready")
				e.createReferenced(ref, target, accountName, false)
				_, err = e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.ready().Reason).To(Equal(ref.kind + "NotReady"))
				Expect(e.store.parentIDs).To(BeEmpty())
			})

			It("refuses a "+ref.kind+" that uses another CloudflareAccount", func() {
				e.createParent(true)
				e.createReferenced(ref, target, otherAccountName, true)
				createReferencing()
				_, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.ready().Reason).To(Equal(reasonAccountMismatch))
				Expect(e.ready().Message).To(ContainSubstring(otherAccountName))
				Expect(e.ready().Message).To(ContainSubstring(accountName))
				Expect(e.store.parentIDs).To(BeEmpty())
			})

			It("points the "+k.noun+" at another "+ref.kind+" in place", func() {
				id := e.synced(nil)
				writes := e.store.writes
				changed := maps.Clone(e.refs)
				changed[ref.field] = e.createReferenced(ref, target, accountName, true)
				obj := e.get()
				ref.set(obj, target)
				Expect(k8sClient.Update(ctx, obj)).To(Succeed())
				_, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())

				object := e.store.objects[id]
				Expect(k.statusID(e.get())).To(Equal(id))
				Expect(t.created(e.get(), changed, &object)).To(BeTrue(), "the object holds what the new "+ref.kind+
					" gives")
				Expect(t.observed(e.get(), &object)).To(BeTrue(), "status records it")
				Expect(e.store.writes).To(Equal(writes + 1))
			})

			It("names "+ref.field+" once observed and pointed at another "+ref.kind+", and writes nothing", func() {
				e.synced(nil)
				setManagementPolicy(ctx, e.get(), reconciler.ManagementPolicyObserve)
				e.createReferenced(ref, target, accountName, true)
				obj := e.get()
				ref.set(obj, target)
				Expect(k8sClient.Update(ctx, obj)).To(Succeed())
				writes := e.store.writes
				_, err := e.reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.ready().Reason).To(Equal(reasonDriftDetected))
				Expect(e.ready().Message).To(ContainSubstring("differs from the spec in: " + ref.field + "."))
				Expect(e.store.writes).To(Equal(writes))
			})

			if ref.optional {
				It("creates the "+k.noun+" without what its "+ref.field+" gives while it is unset", func() {
					e.createParent(true)
					obj := t.newResource(key, parentName)
					obj.SetFinalizers([]string{reconciler.Finalizer})
					ref.set(obj, "")
					Expect(k8sClient.Create(ctx, obj)).To(Succeed())
					_, err := e.reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					unset := maps.Clone(e.refs)
					unset[ref.field] = ""
					object := e.store.objects[k.statusID(e.get())]
					Expect(t.sent(e.get(), unset, e.store.sent[0])).To(BeTrue(), "New is sent nothing for it")
					Expect(t.created(e.get(), unset, &object)).To(BeTrue())
					Expect(e.store.writes).To(Equal(1))
					Expect(e.ready().Status).To(Equal(metav1.ConditionTrue))
				})

				It("clears what its "+ref.field+" gave once it is unset", func() {
					e.createParent(true)
					given := maps.Clone(e.refs)
					given[ref.field] = e.createReferenced(ref, target, accountName, true)
					createReferencing()
					_, err := e.reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					id := k.statusID(e.get())
					object := e.store.objects[id]
					Expect(t.created(e.get(), given, &object)).To(BeTrue())
					Expect(t.sent(e.get(), given, e.store.sent[0])).To(BeTrue(), "New is sent what the "+ref.kind+
						" gives")

					writes := e.store.writes
					obj := e.get()
					ref.set(obj, "")
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					_, err = e.reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					unset := maps.Clone(e.refs)
					unset[ref.field] = ""
					object = e.store.objects[id]
					Expect(t.created(e.get(), unset, &object)).To(BeTrue(), "the object holds nothing it gave")
					Expect(e.store.writes).To(Equal(writes + 1))
					Expect(e.ready().Status).To(Equal(metav1.ConditionTrue))
				})
			}

			It("is reconciled once the "+ref.kind+" its "+ref.field+" names is ready, which it watches", func() {
				e.createParent(true)
				createReferencing()
				e.runManager()
				e.eventuallyReady(ref.kind + "NotFound")
				e.createReferenced(ref, target, accountName, true)
				e.eventuallyReady("Synced")
			})

			It("maps a "+ref.kind+" to the resources whose "+ref.field+" names it", func() {
				createReferencing()
				mapper := e.r.crud().resourcesReferencing(k.references[i])
				named := func(name, namespace string) client.Object {
					obj, _ := crudReferencedKinds[ref.kind](types.NamespacedName{Name: name, Namespace: namespace},
						accountName)
					return obj
				}
				Expect(mapper(ctx, named(target, ns))).To(ConsistOf(reconcile.Request{NamespacedName: key}))
				Expect(mapper(ctx, named(target+"-other", ns))).To(BeEmpty())
				Expect(mapper(ctx, named(target, "kube-system"))).To(BeEmpty())

				cancelled, cancel := context.WithCancel(ctx)
				cancel()
				Expect(mapper(cancelled, named(target, ns))).To(BeNil(), "the list fails")
			})
		}

	})
}

// describeCRUDRateLimit adds the specs of a generated kind's reconciles while
// Cloudflare's rate limit holds their token.
func describeCRUDRateLimit[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	ctx, k, key := e.ctx, e.t.kind, e.key
	t, get, ready, reconcileIt, synced, create := e.t, e.get, e.ready, e.reconcileIt, e.synced, e.create

	Describe("rate limiting", func() {
		token := types.NamespacedName{Name: e.secretName, Namespace: crudSpecNamespace}

		// reconcileHeld reconciles the resource, and checks that it made no
		// Cloudflare call, which the fake records the parent's ID of, and
		// comes back later.
		reconcileHeld := func() {
			GinkgoHelper()
			calls := len(e.store.parentIDs)
			result, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(BeNumerically(">", 0))
			Expect(e.store.parentIDs).To(HaveLen(calls), "a reconcile held by a rate limit called Cloudflare")
		}

		It("keeps a Ready resource Ready while held, and applies a changed spec afterwards", func() {
			id := synced(nil)
			holdToken(ctx, token)
			obj := get()
			for _, change := range t.changes {
				change.edit(obj)
			}
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
			reconcileHeld()
			Expect(ready().Status).To(Equal(metav1.ConditionTrue))
			Expect(ready().Reason).To(Equal("Synced"))

			By("applying the spec once the limit lifts")
			releaseToken(ctx, token)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			object := e.store.objects[id]
			Expect(k.matches(get(), &object, e.refs)).To(BeTrue(), "the object is what the spec asks for")
			Expect(ready().ObservedGeneration).To(Equal(get().GetGeneration()))
		})

		It("reports a resource not in sync yet as RateLimited, then creates its "+k.noun, func() {
			e.createParent(true)
			create(key, nil)
			holdToken(ctx, token)
			reconcileHeld()
			Expect(ready().Status).To(Equal(metav1.ConditionFalse))
			Expect(ready().Reason).To(Equal(reasonRateLimited))
			Expect(ready().Message).To(Equal(rateLimitedMessage))
			Expect(e.store.objects).To(BeEmpty())

			By("creating it once the limit lifts")
			releaseToken(ctx, token)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).To(HaveLen(1))
			Expect(ready().Reason).To(Equal("Synced"))
		})

		It("waits out a 429 on a read, with no error, and keeps a Ready resource Ready", func() {
			id := synced(nil)
			e.store.getErr = v7APIError(http.MethodGet, "objects/"+id, http.StatusTooManyRequests, 10000, "rate limited")
			result, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(rateLimitRetryInterval))
			Expect(ready().Status).To(Equal(metav1.ConditionTrue))
			Expect(ready().Reason).To(Equal("Synced"))
		})

		It("waits out a 429 on a delete, with no error, and deletes the resource afterwards", func() {
			id := synced(nil)
			Expect(k8sClient.Delete(ctx, get())).To(Succeed())
			e.store.deleteErr = v7APIError(http.MethodDelete, "objects/"+id, http.StatusTooManyRequests, 10000,
				"rate limited")
			result, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(rateLimitRetryInterval))
			Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))

			By("deleting it once Cloudflare answers")
			e.store.deleteErr = nil
			_, err = reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
		})

		It("keeps a resource's "+k.noun+" and finalizer while held, and deletes both afterwards", func() {
			id := synced(nil)
			holdToken(ctx, token)
			Expect(k8sClient.Delete(ctx, get())).To(Succeed())
			reconcileHeld()
			Expect(e.store.objects).To(HaveKey(id))
			Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))

			By("deleting both once the limit lifts")
			releaseToken(ctx, token)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).NotTo(HaveKey(id))
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
		})
	})
}

// describeCRUDAllowedNamespaces adds the specs of a generated kind's resources
// in a namespace their CloudflareAccount's spec.allowedNamespaces leaves out.
func describeCRUDAllowedNamespaces[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	ctx, k, key := e.ctx, e.t.kind, e.key
	get, ready, reconcileIt, synced, create := e.get, e.ready, e.reconcileIt, e.synced, e.create

	Describe("allowed namespaces", func() {
		// reconcileDenied reconciles the resource, and checks that it made no
		// Cloudflare call, which the fake records the parent's ID of.
		reconcileDenied := func() {
			GinkgoHelper()
			calls := len(e.store.parentIDs)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.parentIDs).To(HaveLen(calls), "a namespace the account leaves out reached Cloudflare")
		}

		It("calls Cloudflare for nothing from a namespace its account leaves out, and carries on once allowed", func() {
			e.createParent(true)
			create(key, nil)
			allowOnlyNamespace(ctx, e.accountName, "some-other-namespace")
			reconcileDenied()
			Expect(ready().Status).To(Equal(metav1.ConditionFalse))
			Expect(ready().Reason).To(Equal(reasonAccountNotAllowed))
			Expect(e.store.objects).To(BeEmpty())

			By("creating the " + k.noun + " once the account allows the namespace")
			allowOnlyNamespace(ctx, e.accountName, key.Namespace)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).To(HaveLen(1))
			Expect(ready().Reason).To(Equal("Synced"))
		})

		It("stops at a namespace the account no longer allows", func() {
			id := synced(nil)
			before := e.store.objects[id]
			allowOnlyNamespace(ctx, e.accountName, "some-other-namespace")
			reconcileDenied()
			Expect(ready().Status).To(Equal(metav1.ConditionFalse))
			Expect(ready().Reason).To(Equal(reasonAccountNotAllowed))
			Expect(e.store.objects[id]).To(Equal(before))
		})

		It("deletes the "+k.noun+" of a resource in a namespace its account allows", func() {
			id := synced(nil)
			allowOnlyNamespace(ctx, e.accountName, key.Namespace)
			Expect(k8sClient.Delete(ctx, get())).To(Succeed())
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).NotTo(HaveKey(id), "a delete from an allowed namespace left the object")
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
		})

		It("deletes a resource in a namespace no longer allowed, and leaves its "+k.noun+", with a Warning Event",
			func() {
				recorder := events.NewFakeRecorder(10)
				SetEventRecorder(recorder)
				DeferCleanup(func() { SetEventRecorder(nil) })

				id := synced(nil)
				for len(recorder.Events) > 0 {
					<-recorder.Events
				}
				allowOnlyNamespace(ctx, e.accountName, "some-other-namespace")
				Expect(k8sClient.Delete(ctx, get())).To(Succeed())
				reconcileDenied()

				Expect(e.store.objects).To(HaveKey(id), "a namespace the account leaves out deleted an object")
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue(),
					"the resource kept its finalizer")
				Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonAccountNotAllowed),
					ContainSubstring("stays in Cloudflare"))))
			})

		if k.accountRef != nil {
			It("is reconciled when its namespace's labels change, if its account picks namespaces by them", func() {
				e.createParent(true)
				create(key, nil)
				namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: key.Namespace}}

				Expect(e.r.crud().resourcesInNamespace(ctx, namespace)).To(BeEmpty(),
					"relabelling a namespace reconciled resources no selector concerns")
				allowOnlyNamespace(ctx, e.accountName, key.Namespace)
				Expect(e.r.crud().resourcesInNamespace(ctx, namespace)).To(ConsistOf(reconcile.Request{NamespacedName: key}))
				other := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "some-other-namespace"}}
				Expect(e.r.crud().resourcesInNamespace(ctx, other)).To(BeEmpty())
			})
		}
	})
}

// describeCRUDWatchScope adds the specs of a generated kind's resources whose
// CloudflareAccount, Zone or referenced resource is outside what their
// installation watches (watchscope.go). A spec's reconciler reads the API
// server, as the manager's cache would read a resource inside the scope: the
// labels of what it finds tell it that it is outside.
func describeCRUDWatchScope[O conditionedObject, A any, R any, L any](e *crudSpecEnv[O, A, R, L]) {
	ctx, k, key, t := e.ctx, e.t.kind, e.key, e.t
	get, ready, create, synced := e.get, e.ready, e.create, e.synced

	Describe("its installation's scope", func() {
		// elsewhere is a namespace that the installation watching the
		// resources' namespace alone does not watch.
		const elsewhere = "scope-elsewhere"
		watching := func() WatchScope { return mustWatchScope(crudSpecNamespace, "", k8sClient) }
		selecting := func() WatchScope { return mustWatchScope("", instanceLabel+"=a", k8sClient) }

		reconcileIn := func(scope WatchScope) {
			GinkgoHelper()
			_, err := e.r.Reconcile(WithWatchScope(ctx, scope), reconcile.Request{NamespacedName: key})
			Expect(err).NotTo(HaveOccurred())
		}
		// reconcileOutside reconciles the resource, and checks that it made no
		// Cloudflare call, which the fake records the parent's ID of.
		reconcileOutside := func(scope WatchScope) {
			GinkgoHelper()
			calls := len(e.store.parentIDs)
			reconcileIn(scope)
			Expect(e.store.parentIDs).To(HaveLen(calls), "a resource outside the scope reached Cloudflare")
		}
		// moveToken points the CloudflareAccount's token at a Secret in
		// namespace, of the same name.
		moveToken := func(namespace string) {
			GinkgoHelper()
			account := &cloudflarev1alpha1.CloudflareAccount{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: e.accountName}, account)).To(Succeed())
			account.Spec.TokenSecretRef.Namespace = namespace
			Expect(k8sClient.Update(ctx, account)).To(Succeed())
		}
		label := func(obj client.Object, at types.NamespacedName) {
			GinkgoHelper()
			Expect(k8sClient.Get(ctx, at, obj)).To(Succeed())
			obj.SetLabels(map[string]string{instanceLabel: "a"})
			Expect(k8sClient.Update(ctx, obj)).To(Succeed())
		}
		// selectParents gives the selector's label to the CloudflareAccount, the
		// Zone of a zone's kind and, with references, the resources the sample
		// references.
		selectParents := func(references bool) {
			GinkgoHelper()
			label(&cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: e.accountName})
			if e.zoned {
				label(&cloudflarev1alpha1.Zone{}, types.NamespacedName{Name: e.zoneName, Namespace: crudSpecNamespace})
			}
			for _, ref := range t.references {
				if references && ref.name != "" {
					obj, _ := crudReferencedKinds[ref.kind](types.NamespacedName{}, "")
					label(obj, types.NamespacedName{Name: ref.name, Namespace: crudSpecNamespace})
				}
			}
		}
		drained := func() *events.FakeRecorder {
			recorder := events.NewFakeRecorder(10)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			return recorder
		}

		It("calls Cloudflare for nothing while its account's token is in a namespace the installation does not "+
			"watch, and carries on once it is in one", func() {
			e.createParent(true)
			create(key, nil)
			moveToken(elsewhere)
			reconcileOutside(watching())
			Expect(ready().Status).To(Equal(metav1.ConditionFalse))
			Expect(ready().Reason).To(Equal(reasonNotWatched))
			Expect(ready().Message).To(Equal(fmt.Sprintf(`CloudflareAccount %q is outside what this kflare `+
				`installation watches: its token Secret is in namespace %q, which this installation does not `+
				`watch (it watches %s)`, e.accountName, elsewhere, crudSpecNamespace)))
			Expect(e.store.objects).To(BeEmpty())

			By("creating the " + k.noun + " once the token is back in a namespace it watches")
			moveToken(crudSpecNamespace)
			reconcileIn(watching())
			Expect(e.store.objects).To(HaveLen(1))
			Expect(ready().Reason).To(Equal("Synced"))
		})

		It("names, in AlreadyExists, the account through which another installation may manage the "+k.noun,
			func() {
				e.createParent(true)
				// Another CloudflareAccount for the same Cloudflare account, whose
				// token Secret is in a namespace this installation does not watch.
				other := &cloudflarev1alpha1.CloudflareAccount{
					ObjectMeta: metav1.ObjectMeta{Name: e.otherAccountName},
					Spec: cloudflarev1alpha1.CloudflareAccountSpec{
						AccountID: e.accountID,
						TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: e.secretName, Namespace: elsewhere,
							Key: "CF_API_TOKEN"},
					},
				}
				Expect(k8sClient.Create(ctx, other)).To(Succeed())
				obj := create(key, nil)
				e.seed("existing", k.key(obj))
				reconcileIn(watching())
				Expect(ready().Reason).To(Equal(reasonAlreadyExists))
				Expect(ready().Message).To(ContainSubstring(k.key(obj)))
				Expect(ready().Message).To(HaveSuffix(fmt.Sprintf(` already exists, and this kflare installation `+
					`did not create it. Another installation may manage it through CloudflareAccount %q, which uses `+
					`the same Cloudflare account but is outside what this installation watches. Set the annotation `+
					`%s: %s to manage it here only if none does: two installations would then manage it`,
					e.otherAccountName, reconciler.AdoptionPolicyAnnotation, reconciler.AdoptionPolicyAdopt)))
				Expect(e.store.writes).To(BeZero())
				Expect(get().GetLabels()).NotTo(HaveKey(k.claimLabel))

				By("saying only that kflare did not create it once this installation manages that account too")
				other.Spec.TokenSecretRef.Namespace = crudSpecNamespace
				Expect(k8sClient.Update(ctx, other)).To(Succeed())
				reconcileIn(watching())
				Expect(ready().Reason).To(Equal(reasonAlreadyExists))
				Expect(ready().Message).To(HaveSuffix(fmt.Sprintf(" already exists and kflare did not create it. To "+
					"manage it, set the annotation %s: %s", reconciler.AdoptionPolicyAnnotation,
					reconciler.AdoptionPolicyAdopt)))
				Expect(e.store.writes).To(BeZero())
			})

		It("returns the error of listing the CloudflareAccounts when it may not adopt the "+k.noun, func() {
			e.createParent(true)
			obj := create(key, nil)
			e.seed("existing", k.key(obj))
			e.failAccountLists(errors.New("accounts unavailable"))
			_, err := e.r.Reconcile(WithWatchScope(ctx, watching()), reconcile.Request{NamespacedName: key})
			Expect(err).To(MatchError("accounts unavailable"))
			Expect(e.store.writes).To(BeZero())
		})

		It("stops at a parent its installation's selector no longer matches", func() {
			id := synced(nil)
			before := e.store.objects[id]
			reconcileOutside(selecting())
			Expect(ready().Status).To(Equal(metav1.ConditionFalse))
			Expect(ready().Reason).To(Equal(reasonNotWatched))
			Expect(e.store.objects[id]).To(Equal(before))

			By("going on once the selector matches them")
			selectParents(true)
			reconcileIn(selecting())
			Expect(ready().Reason).To(Equal("Synced"))
		})

		It("deletes a resource whose account left its installation's scope, and leaves its "+k.noun+
			", with a Warning Event", func() {
			recorder := drained()
			id := synced(nil)
			for len(recorder.Events) > 0 {
				<-recorder.Events
			}
			moveToken(elsewhere)
			Expect(k8sClient.Delete(ctx, get())).To(Succeed())
			reconcileOutside(watching())

			Expect(e.store.objects).To(HaveKey(id), "a resource outside the scope deleted an object")
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue(),
				"the resource kept its finalizer")
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonNotWatched),
				ContainSubstring(fmt.Sprintf(`CloudflareAccount %q is outside`, e.accountName)),
				ContainSubstring("stays in Cloudflare"))))
		})

		if e.zoned {
			It("calls Cloudflare for nothing while its Zone is outside the selector, and carries on once inside", func() {
				e.createParent(true)
				create(key, nil)
				// Everything but the Zone is inside.
				selectParents(true)
				zone := &cloudflarev1alpha1.Zone{}
				Expect(k8sClient.Get(ctx, types.NamespacedName{Name: e.zoneName, Namespace: crudSpecNamespace},
					zone)).To(Succeed())
				zone.Labels = map[string]string{instanceLabel: "b"}
				Expect(k8sClient.Update(ctx, zone)).To(Succeed())

				reconcileOutside(selecting())
				Expect(ready().Reason).To(Equal(reasonNotWatched))
				Expect(ready().Message).To(Equal(fmt.Sprintf(`Zone %q is outside what this kflare installation `+
					`watches: its labels do not match this installation's selector kflare.dev/instance=a`, e.zoneName)))
				Expect(e.store.objects).To(BeEmpty())

				selectParents(true)
				reconcileIn(selecting())
				Expect(ready().Reason).To(Equal("Synced"))
			})

			It("deletes a resource whose Zone left the selector, and leaves its "+k.noun+", with a Warning Event",
				func() {
					recorder := drained()
					id := synced(nil)
					selectParents(true)
					for len(recorder.Events) > 0 {
						<-recorder.Events
					}
					zone := &cloudflarev1alpha1.Zone{}
					Expect(k8sClient.Get(ctx, types.NamespacedName{Name: e.zoneName, Namespace: crudSpecNamespace},
						zone)).To(Succeed())
					zone.Labels = nil
					Expect(k8sClient.Update(ctx, zone)).To(Succeed())
					Expect(k8sClient.Delete(ctx, get())).To(Succeed())
					reconcileOutside(selecting())

					Expect(e.store.objects).To(HaveKey(id))
					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue(),
						"the resource kept its finalizer")
					Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonNotWatched),
						ContainSubstring(fmt.Sprintf(`Zone %q is outside`, e.zoneName)),
						ContainSubstring("stays in Cloudflare"))))
				})
		}

		for _, ref := range t.references {
			if ref.name == "" {
				continue
			}
			It("calls Cloudflare for nothing while the "+ref.kind+" it references is outside the selector", func() {
				e.createParent(true)
				create(key, nil)
				selectParents(false)
				reconcileOutside(selecting())
				Expect(ready().Reason).To(Equal(reasonNotWatched))
				Expect(ready().Message).To(Equal(fmt.Sprintf(`%s %q is outside what this kflare installation `+
					`watches: its labels do not match this installation's selector kflare.dev/instance=a`,
					ref.kind, ref.name)))

				selectParents(true)
				reconcileIn(selecting())
				Expect(ready().Reason).To(Equal("Synced"))
			})
		}
	})
}

// describeCRUDKind runs the shared specs on a generated kind's table.
func describeCRUDKind[O conditionedObject, A any, R any, L any](t crudKindSpecs[O, A, R, L]) bool {
	return Describe(t.kind.name+" (generated specs)", func() {
		k := t.kind
		e := newCRUDSpecEnv(t)
		ctx, ns := e.ctx, crudSpecNamespace
		key, otherKey, accountName := e.key, e.otherKey, e.accountName
		zoneName, otherAccountName, otherZoneName := e.zoneName, e.otherAccountName, e.otherZoneName
		// byKey is set for a kind whose objects their key identifies: it reads
		// them by their key and never lists them. singlePage is set for one
		// whose list is never paged.
		byKey := k.list == nil && k.listAll == nil
		singlePage := k.listAll != nil
		// zoned is set for a zone's kind. Its resources name a Zone, which
		// names the CloudflareAccount; parentName is what a resource names,
		// parentID the ID its calls send, and parentField the spec field.
		zoned, parentName, parentID, parentField := e.zoned, e.parentName, e.parentID, e.parentField
		// addressField is the field that names an object besides the parent
		// and the ID, if the kind has one.
		addressField := ""
		if t.elsewhere != nil {
			addressField = t.elsewhere.field
		}

		// create creates a resource that already carries the finalizer.
		create := func(at types.NamespacedName, annotations map[string]string) O {
			obj := t.newResource(at, parentName)
			obj.SetAnnotations(annotations)
			obj.SetFinalizers([]string{reconciler.Finalizer})
			Expect(k8sClient.Create(ctx, obj)).To(Succeed())
			return obj
		}

		get := func() O {
			obj := k.newObject()
			Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			return obj
		}

		ready := func() metav1.Condition {
			cond := meta.FindStatusCondition(get().GetConditions(), cloudflarev1alpha1.ConditionReady)
			Expect(cond).NotTo(BeNil())
			return *cond
		}

		reconcileIt := func() (ctrl.Result, error) {
			return e.r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		}

		// adopt and adoptOrCreate are the adoption policies' annotations.
		adopt := map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt}
		adoptOrCreate := map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdoptOrCreate}

		seed := e.seed

		// findErr is the error of the call that finds the object a resource
		// would adopt: the list's, or the read by its key.
		findErr := func() *error {
			if byKey {
				return &e.store.getErr
			}
			return &e.store.listErr
		}

		// synced creates a resource and the object it manages.
		synced := func(annotations map[string]string) string {
			e.createParent(true)
			create(key, annotations)
			_, err := reconcileIt()
			Expect(err).NotTo(HaveOccurred())
			Expect(e.store.objects).To(HaveLen(1))
			return k.statusID(get())
		}
		e.create, e.get, e.ready, e.reconcileIt, e.synced = create, get, ready, reconcileIt, synced

		BeforeEach(e.reset)

		AfterEach(func() {
			// Stop the spec's manager first: DeferCleanup would stop it only after
			// this, and a running manager puts back the finalizers forceDelete
			// removes, leaving a resource being deleted for the next spec.
			e.stopManager()
			forceDelete(ctx, k.newObject(), key)
			forceDelete(ctx, k.newObject(), otherKey)
			forceDelete(ctx, &cloudflarev1alpha1.Zone{}, types.NamespacedName{Name: zoneName, Namespace: ns})
			forceDelete(ctx, &cloudflarev1alpha1.Zone{}, types.NamespacedName{Name: otherZoneName, Namespace: ns})
			forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: accountName})
			forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: otherAccountName})
			forceDelete(ctx, &corev1.Secret{}, types.NamespacedName{Name: e.secretName, Namespace: ns})
			// envtest runs no garbage collector, so what a kind's hooks made for
			// a resource outlives it.
			secrets := &corev1.SecretList{}
			Expect(k8sClient.List(ctx, secrets, client.InNamespace(ns))).To(Succeed())
			for i := range secrets.Items {
				if len(secrets.Items[i].OwnerReferences) > 0 {
					Expect(k8sClient.Delete(ctx, &secrets.Items[i])).To(Succeed())
				}
			}
		})

		if zoned {
			describeCRUDZone(e)
			describeCRUDSharedZone(e)
		}
		describeCRUDReferences(e)
		describeCRUDAtOnce(e)
		describeCRUDHandOff(e)
		describeCRUDClaimLabel(e)

		Describe("Reconcile", func() {
			It("returns no error when the resource does not exist", func() {
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
			})

			It("adds the finalizer on the first reconcile without calling Cloudflare", func() {
				Expect(k8sClient.Create(ctx, t.newResource(key, parentName))).To(Succeed())
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
				Expect(e.store.parentIDs).To(BeEmpty())
			})

			It("retries after a minute when the account is not ready", func() {
				e.createParent(false)
				create(key, nil)
				result, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
				Expect(ready().Reason).To(Equal("AccountNotReady"))
			})

			It("reports InvalidToken when no Cloudflare client can be built", func() {
				e.createParent(true)
				create(key, nil)
				e.r = t.newReconciler(k8sClient, func(string) (A, error) { return *new(A), errors.New("bad token") })
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Reason).To(Equal("InvalidToken"))
			})

			It("creates the "+k.noun+", claims it and reports its ID", func() {
				id := synced(nil)
				Expect(e.store.objects).To(HaveKey(id))
				Expect(e.store.parentIDs).To(HaveEach(parentID))
				if byKey {
					Expect(e.store.listPages).To(BeEmpty(), "the "+k.noun+" is read by its "+t.keyField+", never listed")
				} else {
					Expect(e.store.listPages).To(Equal([]int64{1}), "one page holds every object of the account")
				}
				Expect(e.store.writes).To(Equal(1), "the new object is what the spec asks for: nothing to update")
				obj := get()
				object := e.store.objects[id]
				Expect(t.sent(obj, e.refs, e.store.sent[0])).To(BeTrue(), "New is sent every field of the spec")
				Expect(t.created(obj, e.refs, &object)).To(BeTrue(), "the new object holds every field of the spec")
				Expect(t.observed(obj, &object)).To(BeTrue(), "status records the new object")
				if zoned {
					Expect(*k.statusZoneID(obj)).To(Equal(e.zoneID), "status records the zone")
				}
				Expect(e.matches(obj, &object)).To(BeTrue(), "the new object is what the spec asks for")
				Expect(obj.GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
				Expect(ready().Status).To(Equal(metav1.ConditionTrue))
			})

			It("creates the "+k.noun+" with every field the spec sets", func() {
				e.createParent(true)
				obj := t.newResource(key, parentName)
				obj.SetFinalizers([]string{reconciler.Finalizer})
				// The address stays the sample's, where the store's objects are:
				// the elsewhere specs move it.
				for _, edit := range slices.Concat(t.changes, t.immutable) {
					if edit.field != parentField && edit.field != addressField {
						edit.edit(obj)
					}
				}
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.writes).To(Equal(1))
				object := e.store.objects[k.statusID(get())]
				Expect(t.sent(get(), e.refs, e.store.sent[0])).To(BeTrue(), "New is sent every field of the spec")
				Expect(t.created(get(), e.refs, &object)).To(BeTrue(), "the new object holds every field of the spec")
			})

			It("claims with its entry's label, and reports its entry's conflict reason", func() {
				Expect(k.claimLabel).To(Equal(t.claimLabel))
				Expect(k.conflictReason).To(Equal(t.conflictReason))
			})

			It("has the Kyverno policy for a zone shared between clusters let only kflare write its claim label", func() {
				Expect(kyvernoPolicyList("claimLabels")).To(ContainElement(k.claimLabel))
			})

			if t.defaulted != nil {
				It("takes the API's defaults for the fields its sample leaves unset", func() {
					create(key, nil)
					Expect(t.defaulted(get())).To(BeTrue())
				})
			}

			It("writes nothing to Cloudflare once the "+k.noun+" is in sync", func() {
				before := corrections(k.name)
				synced(nil)
				writes, pages := e.store.writes, len(e.store.listPages)
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.writes).To(Equal(writes))
				Expect(e.store.listPages).To(HaveLen(pages), "the object is read by its ID, not found in the list")
				Expect(corrections(k.name)).To(Equal(before), "creating an object corrects nothing")
			})

			It("schedules a drift check after a sync, once the manager sets an interval", func() {
				synced(nil)
				writes := e.store.writes
				expectDriftCheck(reconcileIt)
				Expect(e.store.writes).To(Equal(writes))
			})

			if byKey {
				It("adopts the "+k.noun+" with the same "+t.keyField+" by reading it, without listing", func() {
					e.createParent(true)
					obj := create(key, adopt)
					id := seed("", k.key(obj))
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(e.store.listPages).To(BeEmpty())
					Expect(k.statusID(get())).To(Equal(id))
					Expect(get().GetLabels()).To(HaveKeyWithValue(k.claimLabel, id))
					Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
					Expect(e.store.writes).To(BeZero(), "the adopted object is what the spec asks for")
				})
			} else if singlePage {
				It("adopts the "+k.noun+" with the same "+t.keyField+" from its list, which is never paged", func() {
					e.createParent(true)
					obj := create(key, adopt)
					for i := range 3 {
						seed(fmt.Sprintf("a-%d", i), fmt.Sprintf("other-%d", i))
					}
					seed("z-last", k.key(obj))
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(e.store.listPages).To(Equal([]int64{1}))
					Expect(e.store.objects).To(HaveLen(4), "nothing is created")
					Expect(k.statusID(get())).To(Equal("z-last"))
					Expect(get().GetLabels()).To(HaveKeyWithValue(k.claimLabel, "z-last"))
					Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
					Expect(e.store.writes).To(BeZero(), "the adopted object is what the spec asks for")
				})
			} else {
				It("adopts the "+k.noun+" with the same "+t.keyField+" from a later page of the list", func() {
					e.createParent(true)
					obj := create(key, adopt)
					// A full first page of other objects; the one to adopt sorts last.
					// A page of a list that takes a very large per_page holds fewer,
					// as Cloudflare reports.
					e.store.pageCap = min(t.pageSize, crudSpecFullPage)
					for i := range e.store.pageCap {
						seed(fmt.Sprintf("a-%04d", i), fmt.Sprintf("other-%04d", i))
					}
					seed("z-last", k.key(obj))
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(e.store.listPages[:2]).To(Equal([]int64{1, 2}))
					Expect(e.store.objects).To(HaveLen(int(e.store.pageCap)+1), "nothing is created")
					Expect(k.statusID(get())).To(Equal("z-last"))
					Expect(get().GetLabels()).To(HaveKeyWithValue(k.claimLabel, "z-last"))
					Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
					Expect(e.store.writes).To(BeZero(), "the adopted object is what the spec asks for")
				})
			}

			It("reports AlreadyExists for a "+k.noun+" with the same "+t.keyField+" without an adoption policy, "+
				"and leaves it alone", func() {
				e.createParent(true)
				obj := create(key, nil)
				seed("existing", k.key(obj))
				result, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
				Expect(ready().Reason).To(Equal(reasonAlreadyExists))
				Expect(ready().Message).To(ContainSubstring(k.key(obj)))
				Expect(ready().Message).To(ContainSubstring(reconciler.AdoptionPolicyAnnotation))
				Expect(e.store.writes).To(BeZero())
				Expect(e.store.objects).To(HaveLen(1))
				Expect(k.statusID(get())).To(BeEmpty())
				Expect(get().GetLabels()).NotTo(HaveKey(k.claimLabel))
			})

			It("reports NotFound with the adopt policy when there is no "+k.noun+" to adopt, and creates none",
				func() {
					e.createParent(true)
					create(key, adopt)
					result, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
					Expect(ready().Reason).To(Equal(reasonNotFound))
					Expect(e.store.writes).To(BeZero())
					Expect(e.store.objects).To(BeEmpty())
				})

			It("reports an unknown adoption policy instead of creating or adopting", func() {
				e.createParent(true)
				obj := create(key, map[string]string{reconciler.AdoptionPolicyAnnotation: "Adopt"})
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Reason).To(Equal(reasonInvalidAdoptionPolicy))
				Expect(e.store.objects).To(BeEmpty(), "nothing is created")

				seed("existing", k.key(obj))
				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Reason).To(Equal(reasonInvalidAdoptionPolicy))
				Expect(e.store.writes).To(BeZero())
				Expect(get().GetLabels()).NotTo(HaveKey(k.claimLabel), "nothing is adopted")
			})

			It("creates the "+k.noun+" with the adopt-or-create policy when there is none to adopt", func() {
				e.createParent(true)
				create(key, adoptOrCreate)
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveLen(1))
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
				Expect(ready().Status).To(Equal(metav1.ConditionTrue))
			})

			It("marks the "+k.noun+" it is about to create, so a failed create leaves the mark", func() {
				e.createParent(true)
				obj := create(key, nil)
				e.store.createErr = errors.New("unavailable")
				_, err := reconcileIt()
				Expect(err).To(MatchError("unavailable"))
				Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.CreatingAnnotation, k.key(obj)))

				By("creating it on the next reconcile, which drops the mark with the claim")
				e.store.createErr = nil
				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.CreatingAnnotation))
				Expect(get().GetLabels()).To(HaveKeyWithValue(k.claimLabel, k.statusID(get())))
			})

			It("finds the "+k.noun+" it was creating when neither its claim nor its status was recorded", func() {
				e.createParent(true)
				obj := t.newResource(key, parentName)
				id := seed("created", k.key(obj))
				create(key, map[string]string{reconciler.CreatingAnnotation: k.key(obj)})
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Status).To(Equal(metav1.ConditionTrue))
				Expect(k.statusID(get())).To(Equal(id))
				Expect(e.store.writes).To(BeZero(), "nothing is created")
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation), "it is not adopted")
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.CreatingAnnotation))
			})

			It("finds the "+k.noun+" it claimed when its status was not recorded", func() {
				e.createParent(true)
				obj := create(key, nil)
				id := seed("claimed", k.key(obj))
				obj.SetLabels(map[string]string{k.claimLabel: id})
				Expect(k8sClient.Update(ctx, obj)).To(Succeed())
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Status).To(Equal(metav1.ConditionTrue))
				Expect(k.statusID(get())).To(Equal(id))
				Expect(e.store.writes).To(BeZero())
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			})

			It("acts on no stale read of a resource whose status records no "+k.noun, func() {
				e.createParent(true)
				create(key, adoptOrCreate)
				stale := get()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				version, calls, writes := get().GetResourceVersion(), len(e.store.parentIDs), e.store.writes

				By("stopping when the cache has not seen what the reconcile that created it wrote")
				result, err := e.reconcileStale(stale, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue(), "the watch event that brings the cache up to date reconciles it")
				Expect(e.store.parentIDs).To(HaveLen(calls), "Cloudflare is not called")
				Expect(get().GetResourceVersion()).To(Equal(version), "the resource is left as it is")
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation),
					"the "+k.noun+" it created is not taken for one to adopt")

				By("reconciling as the API server has it once the cache has caught up")
				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.writes).To(Equal(writes))
			})

			It("returns a failed read of the resource from the API server for back-off", func() {
				e.createParent(true)
				obj := create(key, nil)
				base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
				Expect(err).NotTo(HaveOccurred())
				apiServer := interceptor.NewClient(base, interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return errors.New("unavailable")
					},
				})
				_, err = e.reconcileStale(obj, apiServer)
				Expect(err).To(MatchError("unavailable"))
				Expect(e.store.parentIDs).To(BeEmpty(), "Cloudflare is not called")
			})

			It("stops when the resource is gone from the API server but not yet from the cache", func() {
				e.createParent(true)
				stale := create(key, nil)
				forceDelete(ctx, k.newObject(), key)
				result, err := e.reconcileStale(stale, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue())
				Expect(e.store.parentIDs).To(BeEmpty(), "Cloudflare is not called")
			})

			if !byKey {
				It("creates the "+k.noun+" when the one it would adopt is gone before it is read", func() {
					e.createParent(true)
					obj := create(key, adoptOrCreate)
					seed("listed", k.key(obj))
					e.store.getErr = fakeCRUDNotFound(http.MethodGet, parentID, "listed")
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					id := k.statusID(get())
					Expect(id).NotTo(Equal("listed"))
					Expect(e.store.objects).To(HaveKey(id))
					Expect(ready().Status).To(Equal(metav1.ConditionTrue))
					Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation), "it created this one")
				})
			}

			It("returns a failed read of the "+k.noun+" it would adopt for back-off", func() {
				e.createParent(true)
				obj := create(key, adopt)
				seed("listed", k.key(obj))
				e.store.getErr = errors.New("unavailable")
				_, err := reconcileIt()
				Expect(err).To(MatchError("unavailable"))
				Expect(e.store.objects).To(HaveLen(1), "nothing is created")
			})

			// claimedBy creates, at otherKey, a resource that names parent, a
			// CloudflareAccount or a Zone, and claims the object with the
			// sample's key, and stores that object.
			claimedBy := func(parent string) {
				other := t.newResource(otherKey, parent)
				other.SetFinalizers([]string{reconciler.Finalizer})
				Expect(k8sClient.Create(ctx, other)).To(Succeed())
				other.SetLabels(map[string]string{k.claimLabel: seed("taken", k.key(other))})
				Expect(k8sClient.Update(ctx, other)).To(Succeed())
			}

			// expectConflict reconciles the resource, and expects it to report
			// that the resource at otherKey manages its object.
			expectConflict := func() {
				GinkgoHelper()
				result, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
				Expect(ready().Reason).To(Equal(k.conflictReason))
				Expect(ready().Message).To(ContainSubstring(otherKey.String()))
				Expect(e.store.writes).To(BeZero())
			}

			// expectAdopted reconciles the resource, and expects it to adopt the
			// object with the sample's key.
			expectAdopted := func() {
				GinkgoHelper()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Status).To(Equal(metav1.ConditionTrue), ready().Message)
				Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
				Expect(e.store.writes).To(BeZero())
			}

			// otherParent is a second CloudflareAccount, or Zone for a zone's
			// kind, which e.createOtherParent creates.
			otherParent, parentKind, cloudflareParent := e.otherParent, e.parentKind, e.cloudflareParent

			if !k.sharedObjects {
				It("reports "+k.conflictReason+" instead of taking over a "+k.noun+" another "+k.name+" manages", func() {
					e.createParent(true)
					claimedBy(parentName)
					create(key, nil)
					expectConflict()
				})

				It("reports "+k.conflictReason+" for a claim made through another "+parentKind+" for the same "+
					cloudflareParent, func() {
					e.createParent(true)
					e.createOtherParent(true)
					claimedBy(otherParent)
					create(key, adopt)
					expectConflict()
				})

				It("returns a failed read of a claimant's "+parentKind+" for back-off", func() {
					e.createParent(true)
					claimedBy(otherParent)
					create(key, adopt)
					e.failGets(otherParent, errors.New("parent unavailable"))
					_, err := reconcileIt()
					Expect(err).To(MatchError("parent unavailable"))
					Expect(e.store.writes).To(BeZero())
				})
			}

			It("adopts a "+k.noun+" whose ID a resource claims in another "+cloudflareParent, func() {
				e.createParent(true)
				e.createOtherParent(false)
				claimedBy(otherParent)
				create(key, adopt)
				expectAdopted()
			})

			It("adopts a "+k.noun+" that a resource whose "+parentKind+" is gone claims", func() {
				e.createParent(true)
				claimedBy(otherParent)
				create(key, adopt)
				expectAdopted()
			})

			It("adopts a "+k.noun+" though another "+k.name+" claims another", func() {
				e.createParent(true)
				other := t.newResource(otherKey, parentName)
				other.SetLabels(map[string]string{k.claimLabel: "another"})
				Expect(k8sClient.Create(ctx, other)).To(Succeed())
				obj := create(key, adopt)
				seed("existing", k.key(obj))
				expectAdopted()
			})

			if move := t.elsewhere; move != nil {
				// createElsewhere creates the resource with the sample's spec
				// moved to another address, and annotations.
				createElsewhere := func(annotations map[string]string) O {
					obj := t.newResource(key, parentName)
					obj.SetAnnotations(annotations)
					obj.SetFinalizers([]string{reconciler.Finalizer})
					move.edit(obj)
					Expect(k8sClient.Create(ctx, obj)).To(Succeed())
					return obj
				}

				It("adopts the "+k.noun+" with the same "+t.keyField+" after "+move.what+", though another "+k.name+
					" claims the one at the sample's", func() {
					e.createParent(true)
					claimedBy(parentName)
					obj := createElsewhere(adopt)
					id := k.key(obj)
					if !byKey {
						id = "elsewhere"
					}
					e.store.at(move.scope)[id] = t.seed(id, k.key(obj), e.refs)
					expectAdopted()
					Expect(k.statusID(get())).To(Equal(id))
					Expect(e.store.objects).To(HaveLen(1), "the claimed one is left alone")
				})

				It("creates its own "+k.noun+" after "+move.what+", rather than adopting the one at the sample's",
					func() {
						e.createParent(true)
						seed("existing", k.key(t.newResource(key, parentName)))
						createElsewhere(adoptOrCreate)
						_, err := reconcileIt()
						Expect(err).NotTo(HaveOccurred())
						Expect(ready().Status).To(Equal(metav1.ConditionTrue), ready().Message)
						Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation))
						Expect(e.store.at(move.scope)).To(HaveKey(k.statusID(get())))
						Expect(e.store.objects).To(HaveLen(1), "the one at the sample's is left alone")
					})
			}

			// An object identified by its key comes back under the same ID;
			// another kind's under a new one.
			expectRecreated := func(id string, writes int) {
				GinkgoHelper()
				newID := k.statusID(get())
				Expect(e.store.writes).To(Equal(writes+1), "one create")
				if !byKey {
					Expect(newID).NotTo(Equal(id))
				}
				Expect(e.store.objects).To(HaveKey(newID))
				Expect(get().GetLabels()).To(HaveKeyWithValue(k.claimLabel, newID))
			}

			It("recreates the "+k.noun+" when it was deleted outside kflare", func() {
				id := synced(nil)
				writes, before := e.store.writes, corrections(k.name)
				delete(e.store.objects, id)
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				expectRecreated(id, writes)
				Expect(corrections(k.name)).To(Equal(before+1), "a correction of drift")
			})

			It("recreates an adopted "+k.noun+" deleted outside kflare as its own with adopt-or-create", func() {
				e.createParent(true)
				obj := create(key, adoptOrCreate)
				id := seed("existing", k.key(obj))
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(get().GetAnnotations()).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))

				writes := e.store.writes
				delete(e.store.objects, id)
				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				expectRecreated(id, writes)
				Expect(get().GetAnnotations()).NotTo(HaveKey(reconciler.AdoptedAnnotation), "kflare created this one")
			})

			It("reports NotFound with the adopt policy when an adopted "+k.noun+" is deleted outside kflare",
				func() {
					e.createParent(true)
					obj := create(key, adopt)
					id := seed("existing", k.key(obj))
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())

					delete(e.store.objects, id)
					writes := e.store.writes
					_, err = reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(ready().Reason).To(Equal(reasonNotFound))
					Expect(e.store.writes).To(Equal(writes), "nothing is created")
				})

			for _, change := range t.changes {
				It("updates the "+k.noun+" in place after "+change.what, func() {
					id := synced(nil)
					writes, before := e.store.writes, corrections(k.name)
					obj := get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())

					obj = get()
					Expect(k.statusID(obj)).To(Equal(id))
					object := e.store.objects[id]
					Expect(e.matches(obj, &object)).To(BeTrue(), "the object is what the edited spec asks for")
					Expect(e.store.writes).To(Equal(writes + 1))
					Expect(ready().Status).To(Equal(metav1.ConditionTrue))
					Expect(corrections(k.name)).To(Equal(before), "a changed spec is no drift")
				})

				It("writes the "+k.noun+" back after "+change.what+" made outside kflare", func() {
					id := synced(nil)
					stale := e.store.objects[id]
					obj := get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(ready().Status).To(Equal(metav1.ConditionTrue))

					// Cloudflare now differs from a spec that has not changed.
					e.store.objects[id] = stale
					writes, before := e.store.writes, corrections(k.name)
					_, err = reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					object := e.store.objects[id]
					Expect(e.matches(get(), &object)).To(BeTrue(), "the object is what the spec asks for again")
					Expect(e.store.writes).To(Equal(writes + 1))
					Expect(corrections(k.name)).To(Equal(before + 1))
				})
			}

			if len(t.changes) > 0 {
				change := t.changes[0]
				It("sets TerminalError when Cloudflare refuses an update", func() {
					synced(nil)
					e.store.updateErr = v7APIError(http.MethodPut, "parents/"+parentID+"/objects", http.StatusBadRequest,
						1000, "refused")
					obj := get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					result, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(result.IsZero()).To(BeTrue())
					Expect(ready().Reason).To(Equal("TerminalError"))
					Expect(ready().Message).To(Equal("Terminal Cloudflare API error: refused (1000)"))
				})

				It("updates nothing on a stale read of its spec", func() {
					id := synced(nil)
					stale := get()
					obj := get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					updated, version, writes := e.store.objects[id], get().GetResourceVersion(), e.store.writes

					result, err := e.reconcileStale(stale, nil)
					Expect(err).NotTo(HaveOccurred())
					Expect(result.IsZero()).To(BeTrue(), "the watch event that brings the cache up to date reconciles it")
					Expect(e.store.writes).To(Equal(writes), "the "+k.noun+" is not taken back to the spec before "+
						change.what)
					Expect(e.store.objects[id]).To(Equal(updated))
					Expect(get().GetResourceVersion()).To(Equal(version), "the resource is left as it is")
				})

				It("returns a failed update for back-off", func() {
					id := synced(nil)
					before := e.store.objects[id]
					e.store.updateErr = errors.New("unavailable")
					obj := get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(Succeed())
					_, err := reconcileIt()
					Expect(err).To(MatchError("unavailable"))
					Expect(e.store.objects[id]).To(Equal(before))
				})
			}

			It("returns retryable errors for back-off", func() {
				e.createParent(true)
				create(key, nil)
				*findErr() = errors.New("connection reset")
				_, err := reconcileIt()
				Expect(err).To(MatchError("connection reset"))
				Expect(ready().Reason).To(Equal("APIError"))

				*findErr() = nil
				e.store.createErr = errors.New("unavailable")
				_, err = reconcileIt()
				Expect(err).To(MatchError("unavailable"))
			})

			It("records an Event when Ready changes, and none on a reconcile that changes nothing", func() {
				recorder := events.NewFakeRecorder(10)
				SetEventRecorder(recorder)
				DeferCleanup(func() { SetEventRecorder(nil) })
				e.createParent(true)
				create(key, nil)
				*findErr() = errors.New("connection reset")
				_, err := reconcileIt()
				Expect(err).To(MatchError("connection reset"))
				Expect(recorder.Events).To(Receive(Equal("Warning APIError " + ready().Message)))

				*findErr() = nil
				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				cond := ready()
				Expect(cond.Status).To(Equal(metav1.ConditionTrue))
				Expect(recorder.Events).To(Receive(Equal("Normal " + cond.Reason + " " + cond.Message)))

				_, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(recorder.Events).To(BeEmpty(), "a reconcile that changes nothing records nothing")
			})

			It("returns a failed read of the "+k.noun+" for back-off", func() {
				synced(nil)
				e.store.getErr = v7APIError(http.MethodGet, "parents/"+parentID+"/objects/1",
					http.StatusServiceUnavailable, 0, "")
				_, err := reconcileIt()
				Expect(err).To(MatchError(e.store.getErr))
				Expect(ready().Reason).To(Equal("APIError"))
				Expect(ready().Message).To(Equal("Cloudflare API error: HTTP 503 Service Unavailable"))
			})

			It("keeps its error paths as they are with a drift check interval", func() {
				turnOnDriftChecks()
				synced(nil)

				By("returning a retryable error for back-off, with nothing scheduled")
				e.store.getErr = v7APIError(http.MethodGet, "parents/"+parentID+"/objects/1",
					http.StatusServiceUnavailable, 0, "")
				result, err := reconcileIt()
				Expect(err).To(MatchError(e.store.getErr))
				Expect(result).To(BeZero())
				Expect(ready().Reason).To(Equal("APIError"))

				By("waiting for a change after a terminal error")
				e.store.getErr = v7APIError(http.MethodGet, "parents/"+parentID+"/objects/1", http.StatusForbidden,
					10000, "forbidden")
				result, err = reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeZero())
				Expect(ready().Reason).To(Equal("TerminalError"))
			})
		})

		Describe("deletion", func() {
			startDeletion := func() {
				Expect(k8sClient.Delete(ctx, get())).To(Succeed())
			}
			expectGone := func() {
				Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
			}

			It("deletes the "+k.noun+" from Cloudflare and removes the finalizer", func() {
				synced(nil)
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(BeEmpty())
				expectGone()
			})

			It("deletes the "+k.noun+" its claim names when no status recorded it", func() {
				synced(nil)
				// A reconcile claims the object before it writes status, and may
				// fail in between.
				Expect(k8sClient.Status().Update(ctx, clearedStatus(k, get()))).To(Succeed())
				Expect(k.statusID(get())).To(BeEmpty())
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(BeEmpty())
				expectGone()
			})

			It("keeps the "+k.noun+" with the retain policy", func() {
				synced(map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain})
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveLen(1))
				expectGone()
			})

			It("keeps the "+k.noun+" it created when the default deletion policy is retain", func() {
				Expect(reconciler.SetDefaultDeletionPolicy(reconciler.DeletionPolicyRetain)).To(Succeed())
				DeferCleanup(reconciler.SetDefaultDeletionPolicy, reconciler.DeletionPolicyDelete)
				synced(nil)
				writes := e.store.writes
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveLen(1))
				Expect(e.store.writes).To(Equal(writes))
				expectGone()
			})

			// adopted creates a resource with annotations that adopts an
			// existing object.
			adopted := func(annotations map[string]string) string {
				e.createParent(true)
				obj := create(key, annotations)
				id := seed("existing", k.key(obj))
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(k.statusID(get())).To(Equal(id))
				return id
			}

			It("keeps a "+k.noun+" it adopted", func() {
				id := adopted(adopt)
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(HaveKey(id))
				Expect(e.store.writes).To(BeZero())
				expectGone()
			})

			It("deletes a "+k.noun+" it adopted with the delete policy", func() {
				adopted(map[string]string{
					reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt,
					reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyDelete,
				})
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(e.store.objects).To(BeEmpty())
				expectGone()
			})

			It("finishes when the "+k.noun+" is already gone from Cloudflare", func() {
				id := synced(nil)
				delete(e.store.objects, id)
				startDeletion()
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				expectGone()
			})

			It("refuses deletion as its entry's blockers say", func() {
				Expect(k.deletionBlockers).To(Equal(t.deletionBlockers), "the kind's blockers are not its entry's")
			})

			for _, blocker := range t.deletionBlockers {
				It("keeps the "+k.noun+" and reports "+blocker.reason+" while Cloudflare refuses the delete with "+
					fmt.Sprint(blocker.code)+", and deletes it once Cloudflare no longer does", func() {
					id := synced(nil)
					e.store.deleteErr = v7APIError(http.MethodDelete, "parents/"+parentID+"/objects/"+id,
						http.StatusConflict, blocker.code, "refused")
					startDeletion()
					result, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval), "the object is not watched")
					Expect(ready().Reason).To(Equal(blocker.reason))
					Expect(ready().Message).To(ContainSubstring(k.key(get())))
					Expect(ready().Message).To(ContainSubstring(blocker.message))
					Expect(ready().Message).To(ContainSubstring(reconciler.DeletionPolicyAnnotation + ": " +
						reconciler.DeletionPolicyRetain))
					Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
					Expect(e.store.objects).To(HaveKey(id))

					By("deleting it once Cloudflare takes the delete")
					e.store.deleteErr = nil
					_, err = reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(e.store.objects).To(BeEmpty())
					expectGone()
				})
			}

			It("keeps the finalizer when Cloudflare fails, so deletion is retried", func() {
				synced(nil)
				e.store.deleteErr = errors.New("unavailable")
				startDeletion()
				_, err := reconcileIt()
				Expect(err).To(MatchError("unavailable"))
				Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			})

			It("keeps the finalizer when the credentials cannot be resolved", func() {
				synced(nil)
				forceDelete(ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: accountName})
				startDeletion()
				_, err := reconcileIt()
				Expect(err).To(HaveOccurred())
				Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
			})

			It("returns the error when no Cloudflare client can be built", func() {
				synced(nil)
				e.r = t.newReconciler(k8sClient, func(string) (A, error) { return *new(A), errors.New("bad token") })
				startDeletion()
				_, err := reconcileIt()
				Expect(err).To(MatchError("bad token"))
			})

			It("does nothing for a resource without the finalizer", func() {
				result, err := e.r.crud().reconcileDelete(ctx, k.newObject())
				Expect(err).NotTo(HaveOccurred())
				Expect(result.IsZero()).To(BeTrue())
			})
		})

		Describe("pausing", func() {
			// reconcilePaused reconciles the resource, and checks that it made no
			// Cloudflare call, which the fake records the parent's ID of, and
			// scheduled nothing.
			reconcilePaused := func() {
				GinkgoHelper()
				calls := len(e.store.parentIDs)
				result, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(BeZero())
				Expect(e.store.parentIDs).To(HaveLen(calls), "a paused resource called Cloudflare")
				Expect(ready().Reason).To(Equal(reasonPaused))
			}

			It("calls Cloudflare for nothing while paused, and applies the spec once unpaused", func() {
				id := synced(nil)
				observed := ready().ObservedGeneration
				setPaused(ctx, get(), true)
				obj := get()
				for _, change := range t.changes {
					change.edit(obj)
				}
				Expect(k8sClient.Update(ctx, obj)).To(Succeed())
				reconcilePaused()
				Expect(ready().Status).To(Equal(metav1.ConditionTrue))
				Expect(ready().ObservedGeneration).To(Equal(observed), "the spec changed while paused is not observed")

				By("applying the spec once unpaused")
				setPaused(ctx, get(), false)
				_, err := reconcileIt()
				Expect(err).NotTo(HaveOccurred())
				object := e.store.objects[id]
				Expect(k.matches(get(), &object, e.refs)).To(BeTrue(), "the object is what the spec asks for")
				Expect(ready().Reason).To(Equal("Synced"))
				Expect(ready().ObservedGeneration).To(Equal(get().GetGeneration()))
			})

			It("keeps a paused resource's "+k.noun+" and finalizer when it is deleted, and deletes both once unpaused",
				func() {
					id := synced(nil)
					setPaused(ctx, get(), true)
					Expect(k8sClient.Delete(ctx, get())).To(Succeed())
					reconcilePaused()
					Expect(e.store.objects).To(HaveKey(id))
					Expect(get().GetFinalizers()).To(ContainElement(reconciler.Finalizer))
					Expect(ready().Message).To(Equal(pausedDeletionMessage))

					By("deleting both once unpaused")
					setPaused(ctx, get(), false)
					_, err := reconcileIt()
					Expect(err).NotTo(HaveOccurred())
					Expect(e.store.objects).NotTo(HaveKey(id))
					Expect(apierrors.IsNotFound(k8sClient.Get(ctx, key, k.newObject()))).To(BeTrue())
				})

			It("adds no finalizer to a resource created paused", func() {
				e.createParent(true)
				obj := t.newResource(key, parentName)
				obj.SetAnnotations(map[string]string{reconciler.PausedAnnotation: "true"})
				Expect(k8sClient.Create(ctx, obj)).To(Succeed())
				reconcilePaused()
				Expect(get().GetFinalizers()).To(BeEmpty())
				Expect(ready().Status).To(Equal(metav1.ConditionUnknown))
			})
		})

		describeCRUDObserve(e)

		describeCRUDRateLimit(e)

		describeCRUDAllowedNamespaces(e)

		describeCRUDWatchScope(e)

		describeCRUDGitOpsHealth(e)

		Describe("validation", func() {
			for _, change := range t.immutable {
				It("refuses "+change.what, func() {
					obj := t.newResource(key, parentName)
					if change.setup != nil {
						change.setup(obj)
					}
					Expect(k8sClient.Create(ctx, obj)).To(Succeed())
					obj = get()
					change.edit(obj)
					Expect(k8sClient.Update(ctx, obj)).To(MatchError(ContainSubstring(change.field + " is immutable")))
				})
			}

			for _, invalid := range t.invalid {
				It("refuses "+invalid.what, func() {
					obj := t.newResource(key, parentName)
					invalid.edit(obj)
					Expect(k8sClient.Create(ctx, obj)).To(MatchError(ContainSubstring("spec." + invalid.field)))
				})
			}
		})

		Describe("setup", func() {
			It("builds cloudflare-go v7's service from a token, and refuses an empty one", func() {
				api, err := t.defaultAPI("token")
				Expect(err).NotTo(HaveOccurred())
				Expect(api).To(BeAssignableToTypeOf(t.service))
				_, err = t.defaultAPI("")
				Expect(err).To(HaveOccurred())
			})

			It("uses the production factory when none is injected", func() {
				_, err := t.newReconciler(k8sClient, nil).crud().newAPI("")
				Expect(err).To(HaveOccurred())
			})

			It("registers with a manager, whose API reader reads past its cache", func() {
				mgr, err := manager.New(cfg, manager.Options{
					Controller: config.Controller{SkipNameValidation: new(true)},
				})
				Expect(err).NotTo(HaveOccurred())
				r := t.newReconciler(mgr.GetClient(), nil)
				Expect(r.SetupWithManager(mgr)).To(Succeed())
				Expect(r.crud().apiReader).To(BeIdenticalTo(mgr.GetAPIReader()))
			})

			It("reads the API server through its client without a manager", func() {
				Expect(t.newReconciler(k8sClient, nil).crud().apiReader).To(BeIdenticalTo(k8sClient))
			})

			if !zoned {
				It("maps a CloudflareAccount to the resources that use it", func() {
					create(key, nil)
					account := &cloudflarev1alpha1.CloudflareAccount{ObjectMeta: metav1.ObjectMeta{Name: accountName}}
					Expect(e.r.crud().resourcesForAccount(ctx, account)).To(ConsistOf(reconcile.Request{NamespacedName: key}))
					other := &cloudflarev1alpha1.CloudflareAccount{ObjectMeta: metav1.ObjectMeta{Name: accountName + "-other"}}
					Expect(e.r.crud().resourcesForAccount(ctx, other)).To(BeEmpty())

					cancelled, cancel := context.WithCancel(ctx)
					cancel()
					Expect(e.r.crud().resourcesForAccount(cancelled, account)).To(BeNil(), "the list fails")
				})

				It("counts as a user of its CloudflareAccount", func() {
					create(key, nil)
					deps, err := dependentsOf(ctx, k8sClient, "", accountName, accountDependents)
					Expect(err).NotTo(HaveOccurred())
					Expect(deps).To(ConsistOf(k.name + " " + key.String()))
				})
			}
		})
	})
}

// recordingManager records the runnables added to a manager, among them the
// controllers a setup registers.
type recordingManager struct {
	manager.Manager
	added []manager.Runnable
}

func (m *recordingManager) Add(r manager.Runnable) error {
	m.added = append(m.added, r)
	return m.Manager.Add(r)
}

var _ = Describe("SetupGeneratedReconcilers", func() {
	It("registers the reconciler of every generated kind", func() {
		mgr, err := manager.New(cfg, manager.Options{
			Controller: config.Controller{SkipNameValidation: new(true)},
		})
		Expect(err).NotTo(HaveOccurred())
		recording := &recordingManager{Manager: mgr}
		Expect(SetupGeneratedReconcilers(recording)).To(Succeed())

		// controller-runtime names a controller after its kind, in lower case,
		// in the Name field of a type it does not export.
		names := make([]string, 0, len(recording.added))
		for _, r := range recording.added {
			v := reflect.Indirect(reflect.ValueOf(r))
			Expect(v.Kind()).To(Equal(reflect.Struct), "%T is not a controller", r)
			name := v.FieldByName("Name")
			Expect(name.IsValid()).To(BeTrue(), "%T has no Name field", r)
			names = append(names, name.String())
		}
		// Every generated kind's resources use a CloudflareAccount's
		// credentials directly (account CRUD kinds), reference a Zone (zone
		// CRUD kinds, rule and settings kinds), or reference a Tunnel, which
		// gives their account (TunnelConfiguration).
		want := make([]string, 0, len(generatedAccountDependents)+len(generatedZoneDependents)+1)
		for _, d := range slices.Concat(generatedAccountDependents, generatedZoneDependents) {
			want = append(want, strings.ToLower(d.kind))
		}
		Expect(names).To(ConsistOf(append(want, "tunnelconfiguration")))
	})
})
