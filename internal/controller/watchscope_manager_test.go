/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/accounts"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/kv"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/prometheus/client_golang/prometheus/testutil"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/yaml"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// lockedKVNamespaceAPI serializes a running manager's calls to a fake KV
// service, so that a spec can read the fake's store between them.
type lockedKVNamespaceAPI struct {
	mu  *sync.Mutex
	api KVNamespaceAPI
}

func (l lockedKVNamespaceAPI) New(ctx context.Context, params kv.NamespaceNewParams,
	opts ...option.RequestOption) (*kv.Namespace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.api.New(ctx, params, opts...)
}

func (l lockedKVNamespaceAPI) Get(ctx context.Context, id string, params kv.NamespaceGetParams,
	opts ...option.RequestOption) (*kv.Namespace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.api.Get(ctx, id, params, opts...)
}

func (l lockedKVNamespaceAPI) List(ctx context.Context, params kv.NamespaceListParams,
	opts ...option.RequestOption) (*pagination.V4PagePaginationArray[kv.Namespace], error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.api.List(ctx, params, opts...)
}

func (l lockedKVNamespaceAPI) Update(ctx context.Context, id string, params kv.NamespaceUpdateParams,
	opts ...option.RequestOption) (*kv.Namespace, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.api.Update(ctx, id, params, opts...)
}

func (l lockedKVNamespaceAPI) Delete(ctx context.Context, id string, params kv.NamespaceDeleteParams,
	opts ...option.RequestOption) (*kv.NamespaceDeleteResponse, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.api.Delete(ctx, id, params, opts...)
}

// scopedKV is the KV namespaces of the Cloudflare accounts one installation's
// manager calls, and the DNS records of their zones.
type scopedKV struct {
	mu    sync.Mutex
	store *fakeCRUDStore[kv.Namespace]
	// records answers one call at a time on its own.
	records *fakeCRUDStore[dns.RecordResponse]
}

func newScopedKV() *scopedKV {
	return &scopedKV{store: newFakeCRUDStore[kv.Namespace](kvNamespaceListPageSize, ""),
		records: newFakeCRUDStore[dns.RecordResponse](dnsRecordListPageSize, "")}
}

// dnsRecords returns how many DNS records the zones hold.
func (s *scopedKV) dnsRecords() int {
	s.records.mu.Lock()
	defer s.records.mu.Unlock()
	return len(s.records.objects)
}

func (s *scopedKV) api(string) (KVNamespaceAPI, error) {
	return lockedKVNamespaceAPI{mu: &s.mu, api: fakeKVNamespaceAPI{s.store}}, nil
}

// accountIDs returns the Cloudflare account of each call the manager made.
func (s *scopedKV) accountIDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.store.parentIDs)
}

// objects returns how many KV namespaces the accounts hold.
func (s *scopedKV) objects() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.store.objects)
}

// setupInstallation registers the controllers of an installation the specs
// run: CloudflareAccount, whose fake validates every account as name; and
// KVNamespace and DNSRecord, on kvs.
func setupInstallation(name string, kvs *scopedKV) func(mgr manager.Manager) error {
	return func(mgr manager.Manager) error {
		accounts := &CloudflareAccountReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			NewCFClient: func(string) (CloudflareAccountAPI, error) {
				return &fakeCFClient{account: accounts.Account{Name: name}}, nil
			}}
		if err := accounts.SetupWithManager(mgr); err != nil {
			return err
		}
		kvNamespaces := &KVNamespaceReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			NewKVNamespaceAPI: kvs.api}
		if err := kvNamespaces.SetupWithManager(mgr); err != nil {
			return err
		}
		return (&DNSRecordReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
			NewDNSRecordAPI: func(string) (DNSRecordAPI, error) { return fakeDNSRecordAPI{kvs.records}, nil },
		}).SetupWithManager(mgr)
	}
}

// chartRules reads the rules the chart grants a scoped installation from one
// of the files hack/chartrbac writes.
func chartRules(file string) []rbacv1.PolicyRule {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("..", "..", "helm", "kflare", "files", file))
	Expect(err).NotTo(HaveOccurred())
	var rules []rbacv1.PolicyRule
	Expect(yaml.UnmarshalStrict(data, &rules)).To(Succeed())
	Expect(rules).NotTo(BeEmpty())
	return rules
}

// installationUser returns the config of a new user that holds only what the
// chart grants an installation scoped to namespaces with rbac.namespaced: the
// cluster rules through a ClusterRole, and the namespaced rules through a
// Role in each of namespaces. It returns once the API server applies them.
func installationUser(ctx context.Context, name string, namespaces ...string) *rest.Config {
	GinkgoHelper()
	user, err := testEnv.AddUser(envtest.User{Name: name}, nil)
	Expect(err).NotTo(HaveOccurred())
	subjects := []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}}
	objects := make([]client.Object, 0, 2+2*len(namespaces))
	objects = append(objects,
		&rbacv1.ClusterRole{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: chartRules("manager-cluster-rules.yaml")},
		&rbacv1.ClusterRoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name}, Subjects: subjects,
			RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "ClusterRole", Name: name}})
	for _, namespace := range namespaces {
		objects = append(objects,
			&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
				Rules: chartRules("manager-namespaced-rules.yaml")},
			&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace}, Subjects: subjects,
				RoleRef: rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name}})
	}
	for _, obj := range objects {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
	}

	userClient, err := client.New(user.Config(), client.Options{Scheme: scheme.Scheme})
	Expect(err).NotTo(HaveOccurred())
	Eventually(func(g Gomega) {
		for _, namespace := range namespaces {
			g.Expect(userClient.List(ctx, &corev1.SecretList{}, client.InNamespace(namespace))).To(Succeed())
		}
		g.Expect(userClient.List(ctx, &cloudflarev1alpha1.CloudflareAccountList{})).To(Succeed())
	}, 10*time.Second, 100*time.Millisecond).Should(Succeed())
	By(name + " cannot read the Secrets of a namespace it does not watch")
	Expect(userClient.List(ctx, &corev1.SecretList{}, client.InNamespace("default"))).NotTo(Succeed())
	return user.Config()
}

// grantLeaderElection grants the user name, in namespace, what the chart's
// leader election Role grants an installation in its release namespace
// (templates/rbac.yaml).
func grantLeaderElection(ctx context.Context, name, namespace string) {
	GinkgoHelper()
	objects := []client.Object{
		&rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name + "-leader-election", Namespace: namespace},
			Rules: []rbacv1.PolicyRule{
				{APIGroups: []string{"coordination.k8s.io"}, Resources: []string{"leases"},
					Verbs: []string{"get", "list", "watch", "create", "update", "patch", "delete"}},
				{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"create", "patch"}},
			}},
		&rbacv1.RoleBinding{ObjectMeta: metav1.ObjectMeta{Name: name + "-leader-election", Namespace: namespace},
			Subjects: []rbacv1.Subject{{Kind: rbacv1.UserKind, APIGroup: rbacv1.GroupName, Name: name}},
			RoleRef:  rbacv1.RoleRef{APIGroup: rbacv1.GroupName, Kind: "Role", Name: name + "-leader-election"}},
	}
	for _, obj := range objects {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
	}
}

// eventLog keeps the Events a fake recorder records, for a spec that looks
// for several, in any order.
type eventLog struct {
	recorder *events.FakeRecorder
	seen     []string
}

// newEventLog records the Events of the rest of the spec.
func newEventLog() *eventLog {
	recorder := events.NewFakeRecorder(100)
	SetEventRecorder(recorder)
	DeferCleanup(func() { SetEventRecorder(nil) })
	return &eventLog{recorder: recorder}
}

// all returns every Event recorded so far.
func (l *eventLog) all() []string {
	for {
		select {
		case event := <-l.recorder.Events:
			l.seen = append(l.seen, event)
		default:
			return l.seen
		}
	}
}

// conflicts reads kflare_conflicting_installations.
func conflicts() float64 {
	return testutil.ToFloat64(conflictingInstallations)
}

var _ = Describe("Installations scoped to some namespaces or a label selector", func() {
	ctx := context.Background()
	const timeout, interval = 15 * time.Second, 100 * time.Millisecond

	// publishedOn returns the scope annotations on the Lease at key, once its
	// holder has published its scope there.
	publishedOn := func(key types.NamespacedName) map[string]string {
		GinkgoHelper()
		var published map[string]string
		Eventually(func(g Gomega) {
			lease := &coordinationv1.Lease{}
			g.Expect(k8sClient.Get(ctx, key, lease)).To(Succeed())
			g.Expect(lease.Labels).To(HaveKeyWithValue(watchScopeLabel, "true"))
			published = map[string]string{}
			for _, annotation := range []string{watchNamespacesAnnotation, watchSelectorAnnotation} {
				g.Expect(lease.Annotations).To(HaveKey(annotation))
				published[annotation] = lease.Annotations[annotation]
			}
		}, timeout, interval).Should(Succeed())
		return published
	}

	// createNamespace creates name: envtest runs no namespace controller, so a
	// namespace is never deleted again, and each spec uses its own.
	createNamespace := func(name string) {
		GinkgoHelper()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name}})).To(Succeed())
	}

	// createAccount creates the CloudflareAccount name, with labels, and its
	// token Secret in secretNamespace.
	createAccount := func(name string, labels map[string]string, secretNamespace string) {
		GinkgoHelper()
		secret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-token", Namespace: secretNamespace},
			Data:       map[string][]byte{"CF_API_TOKEN": []byte(name + "-token")},
		}
		Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &corev1.Secret{}, client.ObjectKeyFromObject(secret))
		account := scopedAccount(name, labels, secretNamespace)
		Expect(k8sClient.Create(ctx, account)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: name})
	}

	// createKV creates a KVNamespace at key, with labels, which uses account.
	createKV := func(key types.NamespacedName, labels map[string]string, account string) {
		GinkgoHelper()
		obj := &cloudflarev1alpha1.KVNamespace{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: labels},
			Spec: cloudflarev1alpha1.KVNamespaceSpec{AccountRef: corev1.LocalObjectReference{Name: account},
				Title: key.Namespace + "-" + key.Name},
		}
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.KVNamespace{}, key)
	}

	// expectReady waits for obj's Ready condition at key to have reason, and
	// returns it.
	expectReady := func(obj conditionedObject, key types.NamespacedName, reason string) metav1.Condition {
		GinkgoHelper()
		var ready metav1.Condition
		Eventually(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			cond := meta.FindStatusCondition(obj.GetConditions(), cloudflarev1alpha1.ConditionReady)
			g.Expect(cond).NotTo(BeNil())
			g.Expect(cond.Reason).To(Equal(reason), cond.Message)
			ready = *cond
		}, timeout, interval).Should(Succeed())
		return ready
	}

	// expectUntouched checks, for a while, that no manager reconciled obj at
	// key: it holds no finalizer and no status.
	expectUntouched := func(obj conditionedObject, key types.NamespacedName) {
		GinkgoHelper()
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
			g.Expect(obj.GetFinalizers()).To(BeEmpty())
			g.Expect(obj.GetConditions()).To(BeEmpty())
		}, 2*time.Second, interval).Should(Succeed())
	}

	// accountName returns the name the CloudflareAccount name's validation
	// recorded: the name of the installation whose fake validated it.
	accountName := func(name string) string {
		GinkgoHelper()
		account := &cloudflarev1alpha1.CloudflareAccount{}
		expectReady(account, types.NamespacedName{Name: name}, "Validated")
		return account.Status.AccountName
	}

	// protected reports whether the Secret at key holds the token protection
	// finalizer.
	protected := func(key types.NamespacedName) bool {
		GinkgoHelper()
		secret := &corev1.Secret{}
		Expect(k8sClient.Get(ctx, key, secret)).To(Succeed())
		return controllerutil.ContainsFinalizer(secret, tokenSecretFinalizer)
	}

	It("manages the resources of the namespaces it watches, and the accounts whose token Secret is in one", func() {
		const watched, other = "scope-ns-watched", "scope-ns-other"
		createNamespace(watched)
		createNamespace(other)
		createAccount("scope-ns-account", nil, watched)
		createAccount("scope-ns-elsewhere", nil, other)
		inWatched := types.NamespacedName{Name: "kv", Namespace: watched}
		inOther := types.NamespacedName{Name: "kv", Namespace: other}
		usingElsewhere := types.NamespacedName{Name: "kv-elsewhere", Namespace: watched}
		createKV(inWatched, nil, "scope-ns-account")
		createKV(inOther, nil, "scope-ns-account")
		createKV(usingElsewhere, nil, "scope-ns-elsewhere")

		kvs := newScopedKV()
		startScopedManager(ctx, cfg, mustWatchScope(watched, "", k8sClient), setupInstallation("Watched", kvs))

		Expect(accountName("scope-ns-account")).To(Equal("Watched"))
		Expect(protected(types.NamespacedName{Name: "scope-ns-account-token", Namespace: watched})).To(BeTrue())
		expectReady(&cloudflarev1alpha1.KVNamespace{}, inWatched, "Synced")
		notWatched := expectReady(&cloudflarev1alpha1.KVNamespace{}, usingElsewhere, reasonNotWatched)
		Expect(notWatched.Message).To(Equal(`CloudflareAccount "scope-ns-elsewhere" is outside what this kflare ` +
			`installation watches: its token Secret is in namespace "scope-ns-other", which this installation does ` +
			`not watch (it watches scope-ns-watched)`))

		By("leaving the namespace it does not watch, and the account whose token is there, alone")
		expectUntouched(&cloudflarev1alpha1.KVNamespace{}, inOther)
		expectUntouched(&cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: "scope-ns-elsewhere"})
		Expect(protected(types.NamespacedName{Name: "scope-ns-elsewhere-token", Namespace: other})).To(BeFalse())
		Expect(kvs.objects()).To(Equal(1))
		Expect(kvs.accountIDs()).To(HaveEach("acct-scope-ns-account"))
	})

	It("manages the resources and accounts its selector matches, and says so of a reference outside it", func() {
		const namespace = "scope-selector"
		createNamespace(namespace)
		selected := map[string]string{instanceLabel: "a"}
		createAccount("scope-sel-account", selected, namespace)
		createAccount("scope-sel-other", map[string]string{instanceLabel: "b"}, namespace)
		labelledKV := types.NamespacedName{Name: "kv-a", Namespace: namespace}
		plainKV := types.NamespacedName{Name: "kv-plain", Namespace: namespace}
		createKV(labelledKV, selected, "scope-sel-account")
		createKV(plainKV, nil, "scope-sel-account")

		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: namespace},
			Spec: cloudflarev1alpha1.ZoneSpec{AccountRef: corev1.LocalObjectReference{Name: "scope-sel-account"},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "scope-selector.example.com"}},
		}
		Expect(k8sClient.Create(ctx, zone)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.Zone{}, client.ObjectKeyFromObject(zone))
		record := &cloudflarev1alpha1.DNSRecord{
			ObjectMeta: metav1.ObjectMeta{Name: "www", Namespace: namespace, Labels: selected},
			Spec: cloudflarev1alpha1.DNSRecordSpec{ZoneRef: cloudflarev1alpha1.ZoneReference{Name: "web"},
				Name: "www.scope-selector.example.com", Type: "A", Content: "192.0.2.1"},
		}
		Expect(k8sClient.Create(ctx, record)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record))

		kvs := newScopedKV()
		startScopedManager(ctx, cfg, mustWatchScope("", instanceLabel+"=a", k8sClient), setupInstallation("Selected", kvs))

		Expect(accountName("scope-sel-account")).To(Equal("Selected"))
		expectReady(&cloudflarev1alpha1.KVNamespace{}, labelledKV, "Synced")
		By("telling a Zone the selector leaves out, which the manager's cache does not hold, from a missing one")
		notWatched := expectReady(&cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record), reasonNotWatched)
		Expect(notWatched.Message).To(Equal(`Zone "web" is outside what this kflare installation watches: its labels ` +
			`do not match this installation's selector kflare.dev/instance=a`))
		expectUntouched(&cloudflarev1alpha1.KVNamespace{}, plainKV)
		expectUntouched(&cloudflarev1alpha1.CloudflareAccount{}, types.NamespacedName{Name: "scope-sel-other"})

		By("labelling the Zone, which the cache then holds, and its record's reconcile then reads")
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(zone), zone)).To(Succeed())
		zone.Labels = selected
		Expect(k8sClient.Update(ctx, zone)).To(Succeed())
		expectReady(&cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record), "ZoneNotReady")

		By("unlabelling a resource it manages, which then drops out of its cache, finalizer and all")
		kvA := &cloudflarev1alpha1.KVNamespace{}
		Expect(k8sClient.Get(ctx, labelledKV, kvA)).To(Succeed())
		Expect(kvA.Finalizers).To(ContainElement(reconciler.Finalizer))
		kvA.Labels = nil
		Expect(k8sClient.Update(ctx, kvA)).To(Succeed())
		Expect(k8sClient.Delete(ctx, kvA)).To(Succeed())
		Consistently(func(g Gomega) {
			g.Expect(k8sClient.Get(ctx, labelledKV, kvA)).To(Succeed(), "an installation it no longer selects deleted it")
			g.Expect(kvA.Finalizers).To(ContainElement(reconciler.Finalizer))
		}, 2*time.Second, interval).Should(Succeed())
		Expect(kvs.objects()).To(Equal(1), "the KV namespace of a resource it no longer selects was deleted")
	})

	It("lets two installations with disjoint selectors share a namespace, with only the chart's namespaced RBAC",
		func() {
			const homeA, homeB, shared = "scope-two-a", "scope-two-b", "scope-two-shared"
			for _, namespace := range []string{homeA, homeB, shared} {
				createNamespace(namespace)
			}
			a, b := map[string]string{instanceLabel: "a"}, map[string]string{instanceLabel: "b"}
			createAccount("scope-two-a", a, homeA)
			createAccount("scope-two-b", b, homeB)
			kvA := types.NamespacedName{Name: "kv-a", Namespace: shared}
			kvB := types.NamespacedName{Name: "kv-b", Namespace: shared}
			kvCross := types.NamespacedName{Name: "kv-cross", Namespace: shared}
			createKV(kvA, a, "scope-two-a")
			createKV(kvB, b, "scope-two-b")
			createKV(kvCross, a, "scope-two-b")

			userA := installationUser(ctx, "kflare-scope-two-a", homeA, shared)
			userB := installationUser(ctx, "kflare-scope-two-b", homeB, shared)
			readerA, err := client.New(userA, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			readerB, err := client.New(userB, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			kvsA, kvsB := newScopedKV(), newScopedKV()
			log := newEventLog()
			grantLeaderElection(ctx, "kflare-scope-two-a", homeA)
			grantLeaderElection(ctx, "kflare-scope-two-b", homeB)
			leaseA := types.NamespacedName{Namespace: homeA, Name: "kflare-scope-two-a.kflare.dev"}
			leaseB := types.NamespacedName{Namespace: homeB, Name: "kflare-scope-two-b.kflare.dev"}
			startElectedManager(ctx, userA, mustWatchScope(homeA+","+shared, instanceLabel+"=a", readerA), leaseA,
				setupInstallation("Installation A", kvsA))
			startElectedManager(ctx, userB, mustWatchScope(homeB+","+shared, instanceLabel+"=b", readerB), leaseB,
				setupInstallation("Installation B", kvsB))

			Expect(accountName("scope-two-a")).To(Equal("Installation A"))
			Expect(accountName("scope-two-b")).To(Equal("Installation B"))
			Expect(protected(types.NamespacedName{Name: "scope-two-a-token", Namespace: homeA})).To(BeTrue())
			Expect(protected(types.NamespacedName{Name: "scope-two-b-token", Namespace: homeB})).To(BeTrue())
			expectReady(&cloudflarev1alpha1.KVNamespace{}, kvA, "Synced")
			expectReady(&cloudflarev1alpha1.KVNamespace{}, kvB, "Synced")
			cross := expectReady(&cloudflarev1alpha1.KVNamespace{}, kvCross, reasonNotWatched)
			Expect(cross.Message).To(ContainSubstring(`CloudflareAccount "scope-two-b" is outside what this kflare ` +
				`installation watches: its labels do not match this installation's selector kflare.dev/instance=a`))

			By("each calling Cloudflare with its own accounts only, and validating its own accounts only")
			Consistently(func(g Gomega) {
				g.Expect(kvsA.accountIDs()).To(HaveEach("acct-scope-two-a"))
				g.Expect(kvsB.accountIDs()).To(HaveEach("acct-scope-two-b"))
				for name, validatedBy := range map[string]string{"scope-two-a": "Installation A",
					"scope-two-b": "Installation B"} {
					account := &cloudflarev1alpha1.CloudflareAccount{}
					g.Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, account)).To(Succeed())
					g.Expect(account.Status.AccountName).To(Equal(validatedBy))
				}
			}, 2*time.Second, interval).Should(Succeed())
			Expect(kvsA.objects()).To(Equal(1))
			Expect(kvsB.objects()).To(Equal(1))

			By("each publishing its scope on its Lease, and warning of no overlap")
			Expect(publishedOn(leaseA)).To(Equal(map[string]string{watchNamespacesAnnotation: homeA + "," + shared,
				watchSelectorAnnotation: instanceLabel + "=a"}))
			Expect(publishedOn(leaseB)).To(Equal(map[string]string{watchNamespacesAnnotation: homeB + "," + shared,
				watchSelectorAnnotation: instanceLabel + "=b"}))
			Consistently(func(g Gomega) {
				g.Expect(log.all()).NotTo(ContainElement(ContainSubstring(reasonOverlappingInstallation)))
				g.Expect(conflicts()).To(BeZero())
			}, 2*time.Second, interval).Should(Succeed())

			By("each deleting its own resource's KV namespace")
			for _, key := range []types.NamespacedName{kvA, kvB} {
				Expect(k8sClient.Delete(ctx, &cloudflarev1alpha1.KVNamespace{ObjectMeta: metav1.ObjectMeta{
					Name: key.Name, Namespace: key.Namespace}})).To(Succeed())
			}
			Eventually(func(g Gomega) {
				g.Expect(kvsA.objects()).To(BeZero())
				g.Expect(kvsB.objects()).To(BeZero())
			}, timeout, interval).Should(Succeed())
		})

	It("lets two installations whose selectors overlap reconcile a resource both select to one object, and delete it",
		func() {
			// Installations A and B watch the same namespaces, A by team and B by
			// tier, and call one Cloudflare account: both reconcile what both
			// select, and each warns of the other.
			const home, shared = "scope-overlap-home", "scope-overlap-shared"
			for _, namespace := range []string{home, shared} {
				createNamespace(namespace)
			}
			both := map[string]string{"team": "a", "tier": "web"}
			createAccount("scope-overlap", both, home)
			kv := types.NamespacedName{Name: "kv-both", Namespace: shared}
			createKV(kv, both, "scope-overlap")

			kvs := newScopedKV()
			log := newEventLog()
			for user, selector := range map[string]string{"kflare-overlap-a": "team=a", "kflare-overlap-b": "tier=web"} {
				config := installationUser(ctx, user, home, shared)
				grantLeaderElection(ctx, user, home)
				reader, err := client.New(config, client.Options{Scheme: scheme.Scheme})
				Expect(err).NotTo(HaveOccurred())
				startElectedManager(ctx, config, mustWatchScope(home+","+shared, selector, reader),
					types.NamespacedName{Namespace: home, Name: user + ".kflare.dev"}, setupInstallation("One account", kvs))
			}
			expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, "Synced")
			Consistently(kvs.objects, 2*time.Second, interval).Should(Equal(1), "one KV namespace, not one each")

			By("warning, on each installation's Lease, of the other, whose scope overlaps its own")
			overlap := func(other, otherSelector, selector string) string {
				namespaces := "namespaces " + home + ", " + shared
				return "Warning " + reasonOverlappingInstallation + " The scope of the kflare installation holding " +
					"Lease " + home + "/" + other + ".kflare.dev (" + namespaces + ", resources matching " +
					otherSelector + ") overlaps this installation's (" + namespaces + ", resources matching " +
					selector + "): both reconcile any resource or CloudflareAccount that both select. Give each " +
					"installation namespaces or a selector that the other's leaves out"
			}
			Eventually(log.all, timeout, interval).Should(ContainElements(
				overlap("kflare-overlap-b", "tier=web", "team=a"), overlap("kflare-overlap-a", "team=a", "tier=web")))
			Expect(conflicts()).To(Equal(1.0))
			Consistently(func() int {
				return len(slices.DeleteFunc(slices.Clone(log.all()), func(event string) bool {
					return !strings.Contains(event, reasonOverlappingInstallation)
				}))
			}, 2*time.Second, interval).Should(Equal(2), "an overlap is reported once, not at each check")

			Expect(k8sClient.Delete(ctx, &cloudflarev1alpha1.KVNamespace{ObjectMeta: metav1.ObjectMeta{
				Name: kv.Name, Namespace: kv.Namespace}})).To(Succeed())
			Eventually(kvs.objects, timeout, interval).Should(BeZero())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8sClient.Get(ctx, kv, &cloudflarev1alpha1.KVNamespace{}))
			}, timeout, interval).Should(BeTrue())
		})

	It("leaves, with a Warning Event, the object of a resource relabelled into an installation that cannot use its "+
		"account, and lets the first installation delete it once labelled back", func() {
		const homeA, homeB, shared = "scope-move-a", "scope-move-b", "scope-move-shared"
		for _, namespace := range []string{homeA, homeB, shared} {
			createNamespace(namespace)
		}
		a, b := map[string]string{instanceLabel: "a"}, map[string]string{instanceLabel: "b"}
		createAccount("scope-move-a", a, homeA)
		kv := types.NamespacedName{Name: "kv-moved", Namespace: shared}
		createKV(kv, a, "scope-move-a")
		recorder := events.NewFakeRecorder(100)
		SetEventRecorder(recorder)
		DeferCleanup(func() { SetEventRecorder(nil) })

		kvs := newScopedKV()
		for user, scope := range map[string][2]string{"kflare-move-a": {homeA, "a"}, "kflare-move-b": {homeB, "b"}} {
			config := installationUser(ctx, user, scope[0], shared)
			reader, err := client.New(config, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			startScopedManager(ctx, config, mustWatchScope(scope[0]+","+shared, instanceLabel+"="+scope[1], reader),
				setupInstallation("Installation "+scope[1], kvs))
		}
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, "Synced")
		Expect(kvs.objects()).To(Equal(1))

		relabel := func(labels map[string]string) {
			GinkgoHelper()
			obj := &cloudflarev1alpha1.KVNamespace{}
			Expect(k8sClient.Get(ctx, kv, obj)).To(Succeed())
			patch := client.MergeFrom(obj.DeepCopy())
			obj.SetLabels(labels)
			Expect(k8sClient.Patch(ctx, obj, patch)).To(Succeed())
		}
		By("reporting NotWatched from B, which cannot use A's account")
		relabel(b)
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, reasonNotWatched)

		By("deleting it from A once labelled back")
		relabel(a)
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, "Synced")
		Expect(k8sClient.Delete(ctx, &cloudflarev1alpha1.KVNamespace{ObjectMeta: metav1.ObjectMeta{
			Name: kv.Name, Namespace: kv.Namespace}})).To(Succeed())
		Eventually(kvs.objects, timeout, interval).Should(BeZero())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, kv, &cloudflarev1alpha1.KVNamespace{}))
		}, timeout, interval).Should(BeTrue())

		By("leaving it, with a Warning Event, when deleted while B holds it")
		createKV(kv, a, "scope-move-a")
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, "Synced")
		relabel(b)
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kv, reasonNotWatched)
		Expect(k8sClient.Delete(ctx, &cloudflarev1alpha1.KVNamespace{ObjectMeta: metav1.ObjectMeta{
			Name: kv.Name, Namespace: kv.Namespace}})).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, kv, &cloudflarev1alpha1.KVNamespace{}))
		}, timeout, interval).Should(BeTrue())
		Expect(kvs.objects()).To(Equal(1), "B leaves the KV namespace in Cloudflare")
		Eventually(recorder.Events, timeout, interval).Should(Receive(And(ContainSubstring("Warning "+reasonNotWatched),
			ContainSubstring("stays in Cloudflare"))))
	})

	It("names, in AlreadyExists, the account through which another installation may manage an object of the "+
		"same Cloudflare account, with only the chart's namespaced RBAC", func() {
		const homeA, homeB = "scope-same-a", "scope-same-b"
		createNamespace(homeA)
		createNamespace(homeB)
		createAccount("scope-same-a", nil, homeA)
		createAccount("scope-same-b", nil, homeB)
		// Both accounts are for one Cloudflare account, which both
		// installations call.
		for _, name := range []string{"scope-same-a", "scope-same-b"} {
			account := &cloudflarev1alpha1.CloudflareAccount{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name}, account)).To(Succeed())
			account.Spec.AccountID = "acct-scope-same"
			Expect(k8sClient.Update(ctx, account)).To(Succeed())
		}
		kvs := newScopedKV()
		// createTitled creates a KVNamespace at key, titled "scope-same", which
		// uses account.
		createTitled := func(key types.NamespacedName, account string) {
			GinkgoHelper()
			Expect(k8sClient.Create(ctx, &cloudflarev1alpha1.KVNamespace{
				ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
				Spec: cloudflarev1alpha1.KVNamespaceSpec{AccountRef: corev1.LocalObjectReference{Name: account},
					Title: "scope-same"},
			})).To(Succeed())
			DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.KVNamespace{}, key)
		}
		start := func(home, user, name string) {
			GinkgoHelper()
			config := installationUser(ctx, user, home)
			reader, err := client.New(config, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			startScopedManager(ctx, config, mustWatchScope(home, "", reader), setupInstallation(name, kvs))
		}

		kvA := types.NamespacedName{Name: "kv", Namespace: homeA}
		start(homeA, "kflare-scope-same-a", "Installation A")
		createTitled(kvA, "scope-same-a")
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kvA, "Synced")

		By("refusing a KV namespace of the same title in the other installation, naming the account")
		kvB := types.NamespacedName{Name: "kv", Namespace: homeB}
		start(homeB, "kflare-scope-same-b", "Installation B")
		createTitled(kvB, "scope-same-b")
		exists := expectReady(&cloudflarev1alpha1.KVNamespace{}, kvB, reasonAlreadyExists)
		Expect(exists.Message).To(Equal(`KV namespace "scope-same" already exists, and this kflare installation ` +
			`did not create it. Another installation may manage it through CloudflareAccount "scope-same-a", which ` +
			`uses the same Cloudflare account but is outside what this installation watches. Set the annotation ` +
			`kflare.dev/adoption-policy: adopt to manage it here only if none does: two installations would then ` +
			`manage it`))
		Expect(kvs.objects()).To(Equal(1))
	})

	It("warns, from a standby, of another installation holding its leader election Lease with another scope",
		func() {
			// Two releases in one namespace given the same leaderElectionID: B
			// waits on the Lease A holds, and would manage nothing for as long
			// as A runs.
			const release, homeA, homeB, shared = "scope-lease", "scope-lease-a", "scope-lease-b", "scope-lease-shared"
			for _, namespace := range []string{release, homeA, homeB, shared} {
				createNamespace(namespace)
			}
			a, b := map[string]string{instanceLabel: "a"}, map[string]string{instanceLabel: "b"}
			createAccount("scope-lease-a", a, homeA)
			createAccount("scope-lease-b", b, homeB)
			kvB := types.NamespacedName{Name: "kv-b", Namespace: shared}
			createKV(kvB, b, "scope-lease-b")
			log := newEventLog()

			lease := types.NamespacedName{Namespace: release, Name: "kflare.kflare.dev"}
			start := func(user, home, selector string) {
				GinkgoHelper()
				config := installationUser(ctx, user, home, shared)
				grantLeaderElection(ctx, user, release)
				reader, err := client.New(config, client.Options{Scheme: scheme.Scheme})
				Expect(err).NotTo(HaveOccurred())
				startElectedManager(ctx, config, mustWatchScope(home+","+shared, selector, reader), lease,
					setupInstallation(user, newScopedKV()))
			}
			start("kflare-lease-a", homeA, instanceLabel+"=a")
			Expect(publishedOn(lease)).To(HaveKeyWithValue(watchSelectorAnnotation, instanceLabel+"=a"))
			start("kflare-lease-b", homeB, instanceLabel+"=b")

			Eventually(log.all, timeout, interval).Should(ContainElement("Warning " + reasonSharedLeaderElection +
				" Lease scope-lease/kflare.kflare.dev, which this kflare installation's leader election waits for, is " +
				"held by an installation with another scope (namespaces scope-lease-a, scope-lease-shared, resources " +
				"matching kflare.dev/instance=a), so this one (namespaces scope-lease-b, scope-lease-shared, " +
				"resources matching kflare.dev/instance=b) manages nothing while it runs: give each installation a " +
				"leaderElectionID of its own"))
			expectUntouched(&cloudflarev1alpha1.KVNamespace{}, kvB)
			Expect(publishedOn(lease)).To(HaveKeyWithValue(watchSelectorAnnotation, instanceLabel+"=a"),
				"the standby published its scope on a Lease it does not hold")
			Expect(log.all()).NotTo(ContainElement(ContainSubstring(reasonOverlappingInstallation)))
		})

	It("stops managing, in one installation, the records of a namespace relabelled out of a Zone's "+
		"allowedReferences, leaves their objects when they are deleted, and touches nothing of the other's", func() {
		const homeA, homeB, platform, team = "scope-nsmove-a", "scope-nsmove-b", "scope-nsmove-platform",
			"scope-nsmove-team"
		for _, namespace := range []string{homeA, homeB, platform} {
			createNamespace(namespace)
		}
		access := map[string]string{"kflare-test/zone-access": "web"}
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: team,
			Labels: access}})).To(Succeed())
		a, b := map[string]string{instanceLabel: "a"}, map[string]string{instanceLabel: "b"}
		createAccount("scope-nsmove-a", a, homeA)
		createAccount("scope-nsmove-b", b, homeB)

		// A's Zone, in the platform team's namespace, which lets the namespaces
		// labelled for it use it for www.
		const hostname = "www.scope-nsmove.example.com"
		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: "web", Namespace: platform, Labels: a},
			Spec: cloudflarev1alpha1.ZoneSpec{AccountRef: corev1.LocalObjectReference{Name: "scope-nsmove-a"},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "scope-nsmove.example.com",
					AllowedReferences: []cloudflarev1alpha1.ZoneAllowedReference{{
						Namespaces: *selectorAllowing(access), Hostnames: []string{hostname}}}}},
		}
		Expect(k8sClient.Create(ctx, zone)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.Zone{}, client.ObjectKeyFromObject(zone))
		zone.Status.CloudflareMetadata.ZoneID = "zone-scope-nsmove"
		Expect(updateReady(ctx, k8sClient, zone, "Synced", "synced")).To(Succeed())

		kvB := types.NamespacedName{Name: "kv-b", Namespace: team}
		createKV(kvB, b, "scope-nsmove-b")
		log := newEventLog()

		kvsA, kvsB := newScopedKV(), newScopedKV()
		for user, scope := range map[string][3]string{"kflare-nsmove-a": {homeA + "," + platform, "a", "A"},
			"kflare-nsmove-b": {homeB, "b", "B"}} {
			namespaces := append(strings.Split(scope[0], ","), team)
			config := installationUser(ctx, user, namespaces...)
			reader, err := client.New(config, client.Options{Scheme: scheme.Scheme})
			Expect(err).NotTo(HaveOccurred())
			kvs := kvsA
			if scope[2] == "B" {
				kvs = kvsB
			}
			startScopedManager(ctx, config, mustWatchScope(strings.Join(namespaces, ","), instanceLabel+"="+scope[1],
				reader), setupInstallation("Installation "+scope[2], kvs))
		}
		// A record waits a minute for an account that is not ready yet: nothing
		// watches the account for it.
		Expect(accountName("scope-nsmove-a")).To(Equal("Installation A"))
		record := &cloudflarev1alpha1.DNSRecord{
			ObjectMeta: metav1.ObjectMeta{Name: "www", Namespace: team, Labels: a},
			Spec: cloudflarev1alpha1.DNSRecordSpec{ZoneRef: cloudflarev1alpha1.ZoneReference{Name: "web",
				Namespace: platform}, Name: hostname, Type: "A", Content: "192.0.2.1"},
		}
		Expect(k8sClient.Create(ctx, record)).To(Succeed())
		DeferCleanup(forceDelete, ctx, &cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record))
		expectReady(&cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record), "Synced")
		Expect(kvsA.dnsRecords()).To(Equal(1))
		expectReady(&cloudflarev1alpha1.KVNamespace{}, kvB, "Synced")
		before := &cloudflarev1alpha1.KVNamespace{}
		Expect(k8sClient.Get(ctx, kvB, before)).To(Succeed())
		callsB := len(kvsB.accountIDs())

		By("reporting ZoneReferenceNotAllowed once the namespace loses the Zone's label")
		namespace := &corev1.Namespace{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: team}, namespace)).To(Succeed())
		patch := client.MergeFrom(namespace.DeepCopy())
		delete(namespace.Labels, "kflare-test/zone-access")
		Expect(k8sClient.Patch(ctx, namespace, patch)).To(Succeed())
		expectReady(&cloudflarev1alpha1.DNSRecord{}, client.ObjectKeyFromObject(record), reasonZoneReferenceNotAllowed)

		By("leaving the record in Cloudflare, with a Warning Event, when its resource is deleted")
		Expect(k8sClient.Delete(ctx, record)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8sClient.Get(ctx, client.ObjectKeyFromObject(record),
				&cloudflarev1alpha1.DNSRecord{}))
		}, timeout, interval).Should(BeTrue())
		Expect(kvsA.dnsRecords()).To(Equal(1), "the record was deleted from Cloudflare")
		Eventually(log.all, timeout, interval).Should(ContainElement(And(
			HavePrefix("Warning "+reasonZoneReferenceNotAllowed), HaveSuffix("stays in Cloudflare"))))

		By("leaving the other installation's resource in the namespace as it was")
		Consistently(func(g Gomega) {
			after := &cloudflarev1alpha1.KVNamespace{}
			g.Expect(k8sClient.Get(ctx, kvB, after)).To(Succeed())
			g.Expect(after.ResourceVersion).To(Equal(before.ResourceVersion))
			g.Expect(kvsB.accountIDs()).To(HaveLen(callsB))
			g.Expect(kvsB.dnsRecords()).To(BeZero())
		}, 2*time.Second, interval).Should(Succeed())
		Expect(kvsB.objects()).To(Equal(1))
	})
})
