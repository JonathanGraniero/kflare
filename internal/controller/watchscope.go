/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// reasonNotWatched reports a resource whose CloudflareAccount, or a resource
// it references, is outside what its kflare installation watches: another
// installation's, or nobody's.
const reasonNotWatched = "NotWatched"

// reasonSecretNamespaceNotAllowed reports a resource that names a Secret in a
// namespace where its kflare installation holds no permission on Secrets.
const reasonSecretNamespaceNotAllowed = "SecretNamespaceNotAllowed"

// maxListed caps how many names, of namespaces or CloudflareAccounts, a
// message lists.
const maxListed = 5

// WatchScope is what one kflare installation manages, so that several can
// share a cluster: the resources in the namespaces it watches whose labels
// match its selector, and the CloudflareAccounts whose labels match it and
// whose token Secret is in a namespace it watches. An installation reads only
// the tokens of those accounts, and two installations whose scopes do not
// overlap never manage the same account. The zero WatchScope manages
// everything, as an installation without --watch-namespaces or
// --watch-selector does.
//
// The manager's cache holds only what the scope selects (CacheOptions), so the
// controllers never see another installation's resources, nor their
// finalizers. CloudflareAccounts are the exception: every installation caches
// all of them, so that releasing a token Secret sees every account that uses
// it, and a resource naming another installation's account can say so.
//
// The scope reaches every reconcile and watch handler of a manager through
// their context, which derives from the manager's base context: cmd/main.go
// sets one that carries it (WithWatchScope). A context without a scope, as a
// test that calls Reconcile directly has, manages everything.
type WatchScope struct {
	// namespaces is sorted; nil watches every namespace.
	namespaces []string
	// secretNamespaces is sorted; nil reads and writes Secrets wherever the
	// installation watches.
	secretNamespaces []string
	// selector is nil for an installation that selects every resource.
	selector labels.Selector
	// instanceID goes into the ref of every rule the installation writes
	// (rulesetRuleRef), so that installations in other clusters writing to
	// the same zone tell their rules apart; empty for the refs kflare always
	// derived.
	instanceID string
	// reader reads from the API server, past the manager's cache, to tell a
	// reference the selector leaves out from one to a missing resource.
	reader client.Reader
}

// NewWatchScope returns the scope of an installation that watches the
// namespaces listed in namespaces, separated by commas (every namespace when
// it is empty), and manages the resources and CloudflareAccounts whose labels
// match selector, in the syntax of kubectl's --selector (all of them when it
// is empty). reader reads from the API server, past the manager's cache.
func NewWatchScope(namespaces, selector string, reader client.Reader) (WatchScope, error) {
	scope := WatchScope{reader: reader}
	var err error
	if scope.namespaces, err = parseNamespaces(namespaces); err != nil {
		return WatchScope{}, err
	}
	if strings.TrimSpace(selector) != "" {
		parsed, err := labels.Parse(selector)
		if err != nil {
			return WatchScope{}, fmt.Errorf("selector %q: %w", selector, err)
		}
		scope.selector = parsed
	}
	return scope, nil
}

// parseNamespaces returns the namespaces listed in list, separated by commas,
// sorted and without repeats, or nil when it lists none.
func parseNamespaces(list string) ([]string, error) {
	if strings.TrimSpace(list) == "" {
		return nil, nil
	}
	var namespaces []string
	for name := range strings.SplitSeq(list, ",") {
		name = strings.TrimSpace(name)
		if problems := validation.IsDNS1123Label(name); len(problems) > 0 {
			return nil, fmt.Errorf("namespace %q: %s", name, strings.Join(problems, "; "))
		}
		if !slices.Contains(namespaces, name) {
			namespaces = append(namespaces, name)
		}
	}
	slices.Sort(namespaces)
	return namespaces, nil
}

// WithSecretNamespaces returns the scope of an installation that reads and
// writes Secrets only in the namespaces listed in namespaces, separated by
// commas, as one whose permissions on Secrets are Roles in those namespaces
// must (the chart's secretNamespaces): its cache holds no other Secret, and a
// resource that names one elsewhere reports SecretNamespaceNotAllowed. An
// empty list leaves Secrets to the namespaces the installation watches.
func (s WatchScope) WithSecretNamespaces(namespaces string) (WatchScope, error) {
	var err error
	s.secretNamespaces, err = parseNamespaces(namespaces)
	return s, err
}

// WithInstanceID returns the scope of an installation whose rule refs carry
// id (rulesetRuleRef), as one sharing a zone and phase with an installation
// in another cluster needs: their resources' namespaces and names may be the
// same. id is a DNS label, at most 63 characters of lowercase letters, digits
// and '-'; an empty one keeps the refs without an ID.
func (s WatchScope) WithInstanceID(id string) (WatchScope, error) {
	if id != "" {
		if problems := validation.IsDNS1123Label(id); len(problems) > 0 {
			return WatchScope{}, fmt.Errorf("instance ID %q: %s", id, strings.Join(problems, "; "))
		}
	}
	s.instanceID = id
	return s, nil
}

// String describes the scope, for the manager's log.
func (s WatchScope) String() string {
	namespaces, selector := "every namespace", "every resource"
	if s.namespaces != nil {
		namespaces = "namespaces " + strings.Join(s.namespaces, ", ")
	}
	if s.selector != nil {
		selector = "resources matching " + s.selector.String()
	}
	secrets := ""
	if s.secretNamespaces != nil {
		secrets = ", Secrets in namespaces " + strings.Join(s.secretNamespaces, ", ")
	}
	instance := ""
	if s.instanceID != "" {
		instance = ", instance " + s.instanceID
	}
	return namespaces + ", " + selector + secrets + instance
}

// CacheOptions returns the manager's cache options for the scope: only the
// namespaces it watches, and of kflare's kinds, but for CloudflareAccount,
// only the resources its selector matches. Secrets, ConfigMaps and Namespaces
// are cached whatever their labels: resources name them. Secrets are cached
// only in the scope's Secret namespaces, when it has any: a cluster-wide
// informer would be refused, and the cache would never sync.
func (s WatchScope) CacheOptions(scheme *runtime.Scheme) cache.Options {
	var opts cache.Options
	if s.namespaces != nil {
		opts.DefaultNamespaces = make(map[string]cache.Config, len(s.namespaces))
		for _, namespace := range s.namespaces {
			opts.DefaultNamespaces[namespace] = cache.Config{}
		}
	}
	if s.selector != nil {
		opts.ByObject = map[client.Object]cache.ByObject{}
		for _, obj := range selectedKinds(scheme) {
			opts.ByObject[obj] = cache.ByObject{Label: s.selector}
		}
	}
	if s.secretNamespaces != nil {
		if opts.ByObject == nil {
			opts.ByObject = map[client.Object]cache.ByObject{}
		}
		namespaces := make(map[string]cache.Config, len(s.secretNamespaces))
		for _, namespace := range s.secretNamespaces {
			namespaces[namespace] = cache.Config{}
		}
		opts.ByObject[&corev1.Secret{}] = cache.ByObject{Namespaces: namespaces}
	}
	return opts
}

// selectedKinds returns an empty object of each kind in scheme that a
// selector picks resources of: every kflare kind with a Ready condition but
// CloudflareAccount, which every installation caches whole.
func selectedKinds(scheme *runtime.Scheme) []client.Object {
	var kinds []client.Object
	for kind := range resourceLists(scheme) {
		object, err := scheme.New(cloudflarev1alpha1.GroupVersion.WithKind(kind))
		if err != nil {
			continue
		}
		if _, account := object.(*cloudflarev1alpha1.CloudflareAccount); !account {
			kinds = append(kinds, object.(client.Object))
		}
	}
	slices.SortFunc(kinds, func(a, b client.Object) int {
		return strings.Compare(reflect.TypeOf(a).String(), reflect.TypeOf(b).String())
	})
	return kinds
}

// watches reports whether the scope watches namespace.
func (s WatchScope) watches(namespace string) bool {
	return s.namespaces == nil || slices.Contains(s.namespaces, namespace)
}

// secretNamespaceNotAllowed returns the condition of a resource that names a
// Secret, what (such as its token Secret), in a namespace where the
// installation holds no permission on Secrets, or nil when it may use it. The
// manager's cache cannot read such a Secret, and answers with an error that is
// not a NotFound.
func secretNamespaceNotAllowed(ctx context.Context, what, namespace string) *conditionError {
	scope := watchScopeFrom(ctx)
	if scope.secretNamespaces == nil || slices.Contains(scope.secretNamespaces, namespace) {
		return nil
	}
	return &conditionError{
		Reason: reasonSecretNamespaceNotAllowed,
		Message: fmt.Sprintf("%s is in namespace %q, where this kflare installation may not use Secrets (it may in %s): "+
			"add the namespace to the chart's secretNamespaces", what, namespace, listed(scope.secretNamespaces)),
	}
}

// overlaps reports whether a resource or a CloudflareAccount may fall in both
// s and other: they watch a namespace in common, and some set of labels
// matches both of their selectors. Both installations would reconcile it.
func (s WatchScope) overlaps(other WatchScope) bool {
	shared := s.namespaces == nil || other.namespaces == nil ||
		slices.ContainsFunc(s.namespaces, func(namespace string) bool { return slices.Contains(other.namespaces, namespace) })
	return shared && selectorsOverlap(s.selector, other.selector)
}

// selectorsOverlap reports whether some set of labels matches both a and b,
// either of which may be nil, which matches every set. A requirement names one
// key, so each key's requirements are checked on their own, against values
// that stand for all others: the label missing, each value they name, the
// integers next to those that are integers, which is what bounds Gt and Lt
// leave, and a value none of them names.
func selectorsOverlap(a, b labels.Selector) bool {
	byKey := map[string][]labels.Requirement{}
	for _, selector := range []labels.Selector{a, b} {
		if selector == nil {
			continue
		}
		requirements, _ := selector.Requirements()
		for _, requirement := range requirements {
			byKey[requirement.Key()] = append(byKey[requirement.Key()], requirement)
		}
	}
	for key, requirements := range byKey {
		var unnamed strings.Builder
		unnamed.WriteString("x")
		candidates := []labels.Set{{}}
		for _, requirement := range requirements {
			for _, value := range requirement.ValuesUnsorted() {
				unnamed.WriteString(value)
				candidates = append(candidates, labels.Set{key: value})
				if n, err := strconv.ParseInt(value, 10, 64); err == nil {
					candidates = append(candidates, labels.Set{key: strconv.FormatInt(n-1, 10)},
						labels.Set{key: strconv.FormatInt(n+1, 10)})
				}
			}
		}
		// Longer than any value named, and not an integer.
		candidates = append(candidates, labels.Set{key: unnamed.String()})
		if !slices.ContainsFunc(candidates, func(set labels.Set) bool {
			return !slices.ContainsFunc(requirements, func(r labels.Requirement) bool { return !r.Matches(set) })
		}) {
			return false
		}
	}
	return true
}

// scopeAnnotations returns the annotations by which an installation publishes
// s on its leader election Lease (installationCheck), in the syntax of the
// flags --watch-namespaces and --watch-selector.
func (s WatchScope) scopeAnnotations() map[string]string {
	selector := ""
	if s.selector != nil {
		selector = s.selector.String()
	}
	return map[string]string{watchNamespacesAnnotation: strings.Join(s.namespaces, ","),
		watchSelectorAnnotation: selector}
}

// selects reports whether obj's labels match the scope's selector.
func (s WatchScope) selects(obj client.Object) bool {
	return s.selector == nil || s.selector.Matches(labels.Set(obj.GetLabels()))
}

// accountOutside returns why the installation does not manage account, or ""
// when it does.
func (s WatchScope) accountOutside(account *cloudflarev1alpha1.CloudflareAccount) string {
	if !s.selects(account) {
		return s.labelsOutside()
	}
	if namespace := account.Spec.TokenSecretRef.Namespace; !s.watches(namespace) {
		return fmt.Sprintf("its token Secret is in namespace %q, which %s", namespace, s.namespacesOutside())
	}
	return ""
}

// labelsOutside says why an object whose labels the selector does not match
// is outside the scope.
func (s WatchScope) labelsOutside() string {
	return fmt.Sprintf("its labels do not match this installation's selector %s", s.selector)
}

// namespacesOutside completes a sentence about a namespace outside the scope,
// naming the namespaces it watches.
func (s WatchScope) namespacesOutside() string {
	return fmt.Sprintf("this installation does not watch (it watches %s)", listed(s.namespaces))
}

// listed lists maxListed of names at most, and then how many more there are.
func listed(names []string) string {
	if len(names) > maxListed {
		return fmt.Sprintf("%s and %d more", strings.Join(names[:maxListed], ", "), len(names)-maxListed)
	}
	return strings.Join(names, ", ")
}

// accountsElsewhere returns the names of the CloudflareAccounts for the
// Cloudflare account accountID that this installation does not manage,
// sorted. Another installation may manage objects of that Cloudflare account
// through one of them, which this one cannot tell: what keeps two resources
// from managing one object, a claim or a settings owner, counts the resources
// of one installation only. Every installation caches every account.
func (s WatchScope) accountsElsewhere(ctx context.Context, c client.Reader, accountID string) ([]string, error) {
	accounts := &cloudflarev1alpha1.CloudflareAccountList{}
	if err := c.List(ctx, accounts); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(accounts.Items))
	for i := range accounts.Items {
		if account := &accounts.Items[i]; account.Spec.AccountID == accountID && s.accountOutside(account) != "" {
			names = append(names, account.Name)
		}
	}
	slices.Sort(names)
	return names, nil
}

// listUncached returns the resources of newList's kind that the manager's
// cache holds or will hold, read with reader from the API server instead: those
// with the labels matching, in the namespaces the scope watches, that its
// selector picks. It lists each watched namespace on its own, as an
// installation whose permissions are namespaced (the chart's rbac.namespaced)
// may not list across the cluster. The kind is one the selector applies to:
// not CloudflareAccount.
func (s WatchScope) listUncached(ctx context.Context, reader client.Reader, newList func() client.ObjectList,
	matching labels.Set) ([]client.Object, error) {
	selector := labels.SelectorFromValidatedSet(matching)
	if s.selector != nil {
		requirements, _ := s.selector.Requirements()
		selector = selector.Add(requirements...)
	}
	namespaces := s.namespaces
	if namespaces == nil {
		namespaces = []string{metav1.NamespaceAll}
	}
	var found []client.Object
	for _, namespace := range namespaces {
		items, err := reconciler.List[client.Object](ctx, reader, newList(), client.InNamespace(namespace),
			client.MatchingLabelsSelector{Selector: selector})
		if err != nil {
			return nil, err
		}
		found = append(found, items...)
	}
	return found, nil
}

// eitherOf lists names, quoted, for a sentence that means any one of them:
// "a", "a" or "b", "a", "b" or "c". It lists maxListed of them at most, and
// then how many more there are.
func eitherOf(names []string) string {
	listed := names[:min(len(names), maxListed)]
	quoted := make([]string, len(listed))
	for i, name := range listed {
		quoted[i] = strconv.Quote(name)
	}
	if more := len(names) - len(listed); more > 0 {
		return fmt.Sprintf("%s or %d more", strings.Join(quoted, ", "), more)
	}
	last := len(quoted) - 1
	if last < 1 {
		return strings.Join(quoted, "")
	}
	return strings.Join(quoted[:last], ", ") + " or " + quoted[last]
}

// notWatched returns the condition of a resource that needs what, such as
// CloudflareAccount "main", which why says is outside its installation's
// scope.
func notWatched(what, why string) *conditionError {
	return &conditionError{
		Reason:  reasonNotWatched,
		Message: fmt.Sprintf("%s is outside what this kflare installation watches: %s", what, why),
	}
}

// outsideReference returns why a resource cannot use the object key it
// references, what (such as Zone "web"), which the manager's cache read into
// obj, or failed to with err: the object is outside the installation's scope.
// It returns nil for an object inside it, and for one that is missing: err is
// NotFound, and the API server has no object the selector leaves out either.
func outsideReference(ctx context.Context, key types.NamespacedName, obj client.Object, what string,
	err error) *conditionError {
	scope := watchScopeFrom(ctx)
	if !scope.watches(key.Namespace) {
		return notWatched(what, fmt.Sprintf("it is in namespace %q, which %s", key.Namespace, scope.namespacesOutside()))
	}
	switch {
	case err == nil:
		if !scope.selects(obj) {
			return notWatched(what, scope.labelsOutside())
		}
	case apierrors.IsNotFound(err) && scope.selector != nil && scope.reader != nil:
		// The cache holds only what the selector picks, so an object it leaves
		// out is there all the same.
		uncached := obj.DeepCopyObject().(client.Object)
		if scope.reader.Get(ctx, key, uncached) == nil && !scope.selects(uncached) {
			return notWatched(what, scope.labelsOutside())
		}
	}
	return nil
}

// getReference reads into obj the object key that a resource references,
// what (such as Zone "web"), and returns why the resource cannot use it: it is
// outside the installation's scope (reason NotWatched), or the manager's cache
// cannot read it (notFoundReason, such as ZoneNotFound).
func getReference(ctx context.Context, c client.Reader, key types.NamespacedName, obj client.Object,
	what, notFoundReason string) *conditionError {
	err := c.Get(ctx, key, obj)
	if condErr := outsideReference(ctx, key, obj, what, err); condErr != nil {
		return condErr
	}
	if err != nil {
		return &conditionError{Reason: notFoundReason, Message: fmt.Sprintf("%s not found: %v", what, err)}
	}
	return nil
}

// watchScopeKey is the context key of the installation's WatchScope.
type watchScopeKey struct{}

// WithWatchScope returns a copy of ctx that carries scope. cmd/main.go gives
// the manager such a base context, so that every reconcile and watch handler
// of its controllers manages what scope says.
func WithWatchScope(ctx context.Context, scope WatchScope) context.Context {
	return context.WithValue(ctx, watchScopeKey{}, scope)
}

// watchScopeFrom returns the WatchScope ctx carries, or the zero one, which
// manages everything.
func watchScopeFrom(ctx context.Context) WatchScope {
	scope, _ := ctx.Value(watchScopeKey{}).(WatchScope)
	return scope
}
