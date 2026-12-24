/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	cf "github.com/cloudflare/cloudflare-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// countingWorkers counts a fake's uploads where a spec can read them while a
// manager runs.
type countingWorkers struct {
	*fakeWorkerScriptAPI
	uploads *atomic.Int64
}

func (w countingWorkers) UploadWorker(ctx context.Context, rc *cf.ResourceContainer,
	params cf.CreateWorkerParams) (cf.WorkerScriptResponse, error) {
	w.uploads.Add(1)
	return w.fakeWorkerScriptAPI.UploadWorker(ctx, rc, params)
}

var _ = Describe("WorkerScript hooks", func() {
	const (
		ns          = "default"
		accountName = "ws-hooks-account"
		tokenName   = "ws-hooks-token"
		configMap   = "ws-hooks-code"
		secretName  = "ws-hooks-secret"
		kvName      = "ws-hooks-kv"
		bucketName  = "ws-hooks-bucket"
	)
	ctx := context.Background()
	key := types.NamespacedName{Name: "ws-hooks", Namespace: ns}

	create := func(obj client.Object) {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
	}
	setReady := func(obj conditionedObject) {
		obj.SetConditions([]metav1.Condition{{Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Synced", LastTransitionTime: metav1.Now()}})
		Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
	}
	createSecret := func() *corev1.Secret {
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
			Data: map[string][]byte{"api-key": []byte("value")}}
		create(secret)
		return secret
	}

	secretBound := func(secretKey string) *cloudflarev1alpha1.WorkerScript {
		return &cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
			Spec: cloudflarev1alpha1.WorkerScriptSpec{WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
				Name: "hashed", Script: new("export default {}"),
				Bindings: []cloudflarev1alpha1.WorkerBinding{{Name: "API_KEY",
					SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{Name: secretName, Key: secretKey}}},
			}},
		}
	}

	// hashOf resolves ws against one version of a Secret with the given data.
	// The UID and resourceVersion stay fixed, as no API server would keep them
	// across a change of data, so only what differs between two calls can move
	// the hash.
	hashOf := func(ws *cloudflarev1alpha1.WorkerScript, data map[string][]byte) string {
		c := fake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns, UID: "secret-uid", ResourceVersion: "7"},
			Data:       data,
		}).Build()
		refs := map[string]string{}
		Expect(resolveWorkerUpload(ctx, c, ws, refs)).To(BeNil())
		return refs[workerHashValue]
	}

	It("uploads a Secret's value, and leaves it out of the hash", func() {
		ws := secretBound("api-key")
		one := map[string][]byte{"api-key": []byte("one")}
		two := map[string][]byte{"api-key": []byte("two")}
		Expect(hashOf(ws, one)).To(Equal(hashOf(ws, two)), "two values, in one version of the Secret")
	})

	It("hashes the key a binding reads, the Secret's version unchanged", func() {
		data := map[string][]byte{"api-key": []byte("value"), "other-key": []byte("value")}
		Expect(hashOf(secretBound("api-key"), data)).NotTo(Equal(hashOf(secretBound("other-key"), data)),
			"another key can hold another value, and the Secret's version would not show it")
	})

	It("hashes a Secret's version", func() {
		secret := createSecret()
		ws := secretBound("api-key")
		first := map[string]string{}
		Expect(resolveWorkerUpload(ctx, k8sClient, ws, first)).To(BeNil())
		Expect(workerUpload(ws, first).Bindings["API_KEY"]).To(Equal(cf.WorkerSecretTextBinding{Text: "value"}))

		secret.Labels = map[string]string{"touched": "true"}
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		second := map[string]string{}
		Expect(resolveWorkerUpload(ctx, k8sClient, ws, second)).To(BeNil())
		Expect(second[workerHashValue]).NotTo(Equal(first[workerHashValue]),
			"the same value, in another version of the Secret")
	})

	Describe("a CloudflareAccount's token Secret", func() {
		binding := cloudflarev1alpha1.WorkerBinding{Name: "API_KEY",
			SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{Name: secretName, Key: "api-key"}}
		// accountWithToken creates an account whose token Secret is name, in namespace.
		accountWithToken := func(name, namespace string) *cloudflarev1alpha1.CloudflareAccount {
			account := &cloudflarev1alpha1.CloudflareAccount{
				ObjectMeta: metav1.ObjectMeta{Name: accountName},
				Spec: cloudflarev1alpha1.CloudflareAccountSpec{AccountID: "acct-ws-hooks",
					TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: name, Namespace: namespace, Key: "api-key"}},
			}
			create(account)
			return account
		}
		expectRefused := func(c client.Client) {
			GinkgoHelper()
			value, version, condErr := bindingSecret(ctx, c, ns, binding)
			Expect(condErr).To(Equal(&conditionError{
				Reason: "BindingSecretNotAllowed",
				Message: `Secret default/ws-hooks-secret for binding "API_KEY" holds a CloudflareAccount's API token, ` +
					"which a Worker may not bind: keep the binding's value in a Secret of its own",
			}))
			Expect(value + version).To(BeEmpty())
		}

		It("is not bound by a Worker, nor read for one", func() {
			createSecret()
			accountWithToken(secretName, ns)
			// A client that fails every read: the check comes before the lookup.
			expectRefused(failingReads{k8sClient})
		})

		It("is not bound while an account that named it still protects it", func() {
			createSecret()
			account := accountWithToken(tokenName, ns)
			account.Status.ProtectedTokenSecret = &corev1.SecretReference{Name: secretName, Namespace: ns}
			Expect(k8sClient.Status().Update(ctx, account)).To(Succeed())
			expectRefused(failingReads{k8sClient})
		})

		It("is not bound while it keeps the finalizer of an account that is gone", func() {
			secret := createSecret()
			secret.Finalizers = []string{tokenSecretFinalizer}
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			expectRefused(k8sClient)
		})

		It("leaves a Secret of the same name in another namespace to its Workers", func() {
			createSecret()
			accountWithToken(secretName, "elsewhere")
			value, _, condErr := bindingSecret(ctx, k8sClient, ns, binding)
			Expect(condErr).To(BeNil())
			Expect(value).To(Equal("value"))
		})

		It("is asked for again, and nothing bound, when the accounts cannot be listed", func() {
			createSecret()
			base, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			failing := interceptor.NewClient(base, interceptor.Funcs{
				List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
					return errors.New("no cache")
				},
			})
			value, version, condErr := bindingSecret(ctx, failing, ns, binding)
			Expect(condErr).To(Equal(&conditionError{
				Reason: "BindingSecretNotAllowed",
				Message: `Cannot tell whether Secret default/ws-hooks-secret for binding "API_KEY" holds a ` +
					"CloudflareAccount's API token: no cache",
				retry: true,
			}))
			Expect(value + version).To(BeEmpty())
		})
	})

	It("follows what a Worker is made of, in a running manager", func() {
		create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: tokenName, Namespace: ns},
			Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
		})
		account := &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID:      "ws-hooks-account-id",
				TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: tokenName, Namespace: ns, Key: "CF_API_TOKEN"},
			},
		}
		create(account)
		setReady(account)
		secret := createSecret()
		code := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: configMap, Namespace: ns},
			Data: map[string]string{"worker.js": "export default {}"}}
		create(code)
		accountRef := corev1.LocalObjectReference{Name: accountName}
		kv := &cloudflarev1alpha1.KVNamespace{
			ObjectMeta: metav1.ObjectMeta{Name: kvName, Namespace: ns},
			Spec:       cloudflarev1alpha1.KVNamespaceSpec{AccountRef: accountRef, Title: "ws-hooks"},
		}
		create(kv)
		bucket := &cloudflarev1alpha1.R2Bucket{
			ObjectMeta: metav1.ObjectMeta{Name: bucketName, Namespace: ns},
			Spec:       cloudflarev1alpha1.R2BucketSpec{AccountRef: accountRef, Name: "ws-hooks"},
		}
		create(bucket)
		create(&cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns, Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.WorkerScriptSpec{
				AccountRef: accountRef,
				WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
					Name:               "ws-hooks",
					ScriptConfigMapRef: &cloudflarev1alpha1.WorkerKeyReference{Name: configMap, Key: "worker.js"},
					Bindings: []cloudflarev1alpha1.WorkerBinding{
						{Name: "API_KEY", SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{Name: secretName, Key: "api-key"}},
						{Name: "CACHE", KVNamespaceRef: &corev1.LocalObjectReference{Name: kvName}},
						{Name: "ASSETS", R2BucketRef: &corev1.LocalObjectReference{Name: bucketName}},
					},
				},
			},
		})

		uploads := &atomic.Int64{}
		api := countingWorkers{&fakeWorkerScriptAPI{uploadResp: cf.WorkerScriptResponse{WorkerScript: cf.WorkerScript{
			WorkerMetaData: cf.WorkerMetaData{ID: "ws-hooks", ETAG: "etag", ModifiedOn: time.Now()},
		}}}, uploads}
		startManager(ctx, func(mgr manager.Manager) error {
			return (&WorkerScriptReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme(),
				NewWorkerScriptAPI: func(string) (WorkerScriptAPI, error) { return api, nil }}).SetupWithManager(mgr)
		})
		reason := func() string {
			ws := &cloudflarev1alpha1.WorkerScript{}
			if err := k8sClient.Get(ctx, key, ws); err != nil {
				return err.Error()
			}
			if cond := meta.FindStatusCondition(ws.Status.Conditions, cloudflarev1alpha1.ConditionReady); cond != nil {
				return cond.Reason
			}
			return ""
		}
		const wait = 10 * time.Second

		By("waiting for its KVNamespace, then its R2Bucket, then uploading")
		Eventually(reason, wait).Should(Equal("KVNamespaceNotReady"))
		kv.Status.CloudflareMetadata.NamespaceID = "namespace"
		setReady(kv)
		Eventually(reason, wait).Should(Equal("R2BucketNotReady"))
		setReady(bucket)
		Eventually(uploads.Load, wait).Should(Equal(int64(1)))
		Eventually(reason, wait).Should(Equal("Synced"))

		By("uploading again when its ConfigMap changes")
		code.Data["worker.js"] = "export default { fetch() {} }"
		Expect(k8sClient.Update(ctx, code)).To(Succeed())
		Eventually(uploads.Load, wait).Should(Equal(int64(2)))

		By("uploading again when its Secret changes")
		secret.Data["api-key"] = []byte("rotated")
		Expect(k8sClient.Update(ctx, secret)).To(Succeed())
		Eventually(uploads.Load, wait).Should(Equal(int64(3)))
	})
})

// failingReads is a client whose reads fail the spec.
type failingReads struct {
	client.Client
}

func (failingReads) Get(_ context.Context, key client.ObjectKey, _ client.Object, _ ...client.GetOption) error {
	Fail("read " + key.String())
	return nil
}
