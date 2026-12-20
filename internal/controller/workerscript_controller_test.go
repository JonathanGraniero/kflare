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
	"net/http"
	"slices"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/workers"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// fakeWorkerUpload is an upload as Cloudflare reads it: the script's file
// part, and the metadata's JSON, its bindings by name.
type fakeWorkerUpload struct {
	ScriptName, Script string
	Module             bool
	CompatibilityDate  string
	CompatibilityFlags []string
	Bindings           map[string]fakeWorkerBinding
}

// fakeWorkerBinding is a binding of an upload's metadata.
type fakeWorkerBinding struct {
	Type         string `json:"type"`
	Text         string `json:"text,omitempty"`
	NamespaceID  string `json:"namespace_id,omitempty"`
	BucketName   string `json:"bucket_name,omitempty"`
	Jurisdiction string `json:"jurisdiction,omitempty"`
}

// readWorkerUpload reads upload as Cloudflare would: its metadata from the
// JSON cloudflare-go v7 writes of it. Like Cloudflare, it refuses an upload
// whose metadata names neither a main module nor a body part, or whose syntax
// is not the one the script is sent as.
func readWorkerUpload(scriptName string, upload workerScriptUpload) (fakeWorkerUpload, error) {
	data, err := upload.metadata.MarshalJSON()
	if err != nil {
		return fakeWorkerUpload{}, err
	}
	var metadata struct {
		MainModule         string   `json:"main_module"`
		BodyPart           string   `json:"body_part"`
		CompatibilityDate  string   `json:"compatibility_date"`
		CompatibilityFlags []string `json:"compatibility_flags"`
		Bindings           []struct {
			Name string `json:"name"`
			fakeWorkerBinding
		} `json:"bindings"`
	}
	if err := json.Unmarshal(data, &metadata); err != nil {
		return fakeWorkerUpload{}, err
	}
	if (metadata.MainModule != "") == (metadata.BodyPart != "") || (metadata.MainModule != "") != upload.module {
		return fakeWorkerUpload{}, fmt.Errorf("main module %q and body part %q for a script sent as a module: %t",
			metadata.MainModule, metadata.BodyPart, upload.module)
	}
	result := fakeWorkerUpload{ScriptName: scriptName, Script: upload.script, Module: upload.module,
		CompatibilityDate: metadata.CompatibilityDate, CompatibilityFlags: metadata.CompatibilityFlags,
		Bindings: map[string]fakeWorkerBinding{}}
	for _, b := range metadata.Bindings {
		result.Bindings[b.Name] = b.fakeWorkerBinding
	}
	return result, nil
}

// fakeWorkerScriptAPI is a test double for WorkerScriptAPI. Like
// cloudflare-go v7, every method refuses a call without an account.
type fakeWorkerScriptAPI struct {
	uploadResp workers.ScriptUpdateResponse
	uploadErr  error
	uploads    []fakeWorkerUpload

	workers []workerScriptObject
	listErr error

	deleteErr error
	deletes   []string

	// accountIDs records the account of every call.
	accountIDs []string
	// calls records the method names in call order.
	calls []string
}

func (f *fakeWorkerScriptAPI) record(accountID, method string) error {
	f.accountIDs = append(f.accountIDs, accountID)
	f.calls = append(f.calls, method)
	if accountID == "" {
		return errors.New("missing required account_id parameter")
	}
	return nil
}

func (f *fakeWorkerScriptAPI) Upload(_ context.Context, accountID, scriptName string,
	sent workerScriptUpload) (*workers.ScriptUpdateResponse, error) {
	if err := f.record(accountID, "Upload"); err != nil {
		return nil, err
	}
	upload, err := readWorkerUpload(scriptName, sent)
	if err != nil {
		return nil, err
	}
	f.uploads = append(f.uploads, upload)
	if f.uploadErr != nil {
		return nil, f.uploadErr
	}
	// The account lists the Worker from now on, as uploaded.
	resp := f.uploadResp
	uploaded := workerScriptObject{ID: scriptName, Etag: resp.Etag, ModifiedOn: resp.ModifiedOn}
	f.workers = append(slices.DeleteFunc(f.workers, func(w workerScriptObject) bool { return w.ID == scriptName }),
		uploaded)
	return &resp, nil
}

func (f *fakeWorkerScriptAPI) List(_ context.Context, params workers.ScriptListParams,
	_ ...option.RequestOption) (*pagination.SinglePage[workers.ScriptListResponse], error) {
	if err := f.record(params.AccountID.Value, "List"); err != nil {
		return nil, err
	}
	if f.listErr != nil {
		return nil, f.listErr
	}
	page := &pagination.SinglePage[workers.ScriptListResponse]{}
	for _, w := range f.workers {
		page.Result = append(page.Result, workers.ScriptListResponse{ID: w.ID, Etag: w.Etag, ModifiedOn: w.ModifiedOn})
	}
	return page, nil
}

func (f *fakeWorkerScriptAPI) Delete(_ context.Context, scriptName string, params workers.ScriptDeleteParams,
	_ ...option.RequestOption) (*workers.ScriptDeleteResponse, error) {
	if err := f.record(params.AccountID.Value, "Delete"); err != nil {
		return nil, err
	}
	f.deletes = append(f.deletes, scriptName)
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	return new(workers.ScriptDeleteResponse), nil
}

// reconcilerWithFakeWorkerScriptAPI returns a WorkerScriptReconciler wired to a pre-built fake.
func reconcilerWithFakeWorkerScriptAPI(fake WorkerScriptAPI) *WorkerScriptReconciler {
	return &WorkerScriptReconciler{
		Client: k8sClient,
		Scheme: k8sClient.Scheme(),
		NewWorkerScriptAPI: func(_ string) (WorkerScriptAPI, error) {
			return fake, nil
		},
	}
}

var _ = Describe("WorkerScript Controller", func() {
	const (
		ns             = "default"
		wsName         = "ws-test-worker"
		scriptName     = "ws-test-script"
		accountName    = "ws-test-account"
		apiSecretName  = "ws-test-api-token"
		bindingSecret  = "ws-test-binding-secret"
		codeConfigMap  = "ws-test-code"
		fakeAcctID     = "acct-ws-123"
		inlineCode     = "export default { fetch() { return new Response('hi'); } };"
		deletionPolicy = "kflare.dev/deletion-policy"
	)

	ctx := context.Background()
	wsKey := types.NamespacedName{Name: wsName, Namespace: ns}
	uploadedAt := time.Date(2026, 10, 3, 2, 13, 10, 984591000, time.UTC)
	uploadedAtStr := "2026-10-03T02:13:10.984591Z"

	notFoundErr := func() error {
		return v7APIError(http.MethodDelete, "accounts/"+fakeAcctID+"/workers/scripts/"+scriptName,
			http.StatusNotFound, 10007, "workers.api.error.script_not_found")
	}
	terminalErr := func() error {
		return v7APIError(http.MethodPut, "accounts/"+fakeAcctID+"/workers/scripts/"+scriptName,
			http.StatusForbidden, 10000, "Authentication error")
	}
	uploadResp := func(etag string, modified time.Time) workers.ScriptUpdateResponse {
		return workers.ScriptUpdateResponse{ID: scriptName, Etag: etag, ModifiedOn: modified}
	}

	createAccount := func(ready bool) {
		acct := &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID: fakeAcctID,
				TokenSecretRef: cloudflarev1alpha1.SecretReference{
					Name: apiSecretName, Namespace: ns, Key: "CF_API_TOKEN",
				},
			},
		}
		Expect(k8sClient.Create(ctx, acct)).To(Succeed())
		if ready {
			acct.Status.Conditions = []metav1.Condition{{
				Type:               cloudflarev1alpha1.ConditionReady,
				Status:             metav1.ConditionTrue,
				Reason:             "Validated",
				LastTransitionTime: metav1.Now(),
			}}
			Expect(k8sClient.Status().Update(ctx, acct)).To(Succeed())
		}
	}

	createSecret := func(name string, data map[string][]byte) {
		Expect(k8sClient.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Data:       data,
		})).To(Succeed())
	}

	// baseSpec is an inline module Worker with one binding of each kind.
	baseSpec := func() cloudflarev1alpha1.WorkerScriptSpec {
		return cloudflarev1alpha1.WorkerScriptSpec{
			AccountRef: corev1.LocalObjectReference{Name: accountName},
			WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
				Name:               scriptName,
				Script:             new(inlineCode),
				CompatibilityDate:  "2024-09-23",
				CompatibilityFlags: []string{"nodejs_compat"},
				Bindings: []cloudflarev1alpha1.WorkerBinding{
					{Name: "GREETING", Text: new("hello")},
					{Name: "API_KEY", SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{Name: bindingSecret, Key: "api-key"}},
					{Name: "CACHE", NamespaceID: new("kv-123")},
					{Name: "BUCKET", BucketName: new("assets")},
				},
			},
		}
	}

	createWorker := func(spec cloudflarev1alpha1.WorkerScriptSpec, annotations map[string]string, withFinalizer bool) {
		ws := &cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: ns, Annotations: annotations},
			Spec:       spec,
		}
		if withFinalizer {
			ws.Finalizers = []string{reconciler.Finalizer}
		}
		Expect(k8sClient.Create(ctx, ws)).To(Succeed())
	}

	// readyEnv creates a ready account, its API token, the binding Secret and the Worker.
	readyEnv := func(annotations map[string]string) {
		createAccount(true)
		createSecret(apiSecretName, map[string][]byte{"CF_API_TOKEN": []byte("api-token")})
		createSecret(bindingSecret, map[string][]byte{"api-key": []byte("s3cr3t-value")})
		createWorker(baseSpec(), annotations, true)
	}

	getWorker := func() *cloudflarev1alpha1.WorkerScript {
		ws := &cloudflarev1alpha1.WorkerScript{}
		Expect(k8sClient.Get(ctx, wsKey, ws)).To(Succeed())
		return ws
	}

	setUploadedStatus := func(modifiedOn string) {
		ws := getWorker()
		ws.Status.CloudflareMetadata.ModifiedOn = modifiedOn
		Expect(k8sClient.Status().Update(ctx, ws)).To(Succeed())
	}

	expectReady := func(status metav1.ConditionStatus, reason string) {
		ws := getWorker()
		var cond *metav1.Condition
		for i := range ws.Status.Conditions {
			if ws.Status.Conditions[i].Type == cloudflarev1alpha1.ConditionReady {
				cond = &ws.Status.Conditions[i]
			}
		}
		Expect(cond).NotTo(BeNil())
		Expect(cond.Status).To(Equal(status))
		Expect(cond.Reason).To(Equal(reason))
	}

	reconcileWorker := func(r *WorkerScriptReconciler) (reconcile.Result, error) {
		return r.Reconcile(ctx, reconcile.Request{NamespacedName: wsKey})
	}

	// syncedFake returns a fake whose upload reports uploadedAt and whose list
	// reports the same Worker, as Cloudflare does right after an upload.
	// syncedFake is an account without the Worker, whose first upload
	// Cloudflare stamps with uploadedAt.
	syncedFake := func() *fakeWorkerScriptAPI {
		return &fakeWorkerScriptAPI{uploadResp: uploadResp("etag-1", uploadedAt)}
	}

	startDeletion := func() {
		Expect(k8sClient.Delete(ctx, getWorker())).To(Succeed())
		Expect(getWorker().DeletionTimestamp).NotTo(BeNil())
	}

	expectWorkerGone := func() {
		err := k8sClient.Get(ctx, wsKey, &cloudflarev1alpha1.WorkerScript{})
		Expect(apierrors.IsNotFound(err)).To(BeTrue(), "expected WorkerScript to be deleted, got %v", err)
	}

	AfterEach(func() {
		ws := &cloudflarev1alpha1.WorkerScript{}
		if err := k8sClient.Get(ctx, wsKey, ws); err == nil {
			ws.Finalizers = nil
			_ = k8sClient.Update(ctx, ws)
			_ = k8sClient.Delete(ctx, ws)
		}
		acct := &cloudflarev1alpha1.CloudflareAccount{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: accountName}, acct); err == nil {
			Expect(k8sClient.Delete(ctx, acct)).To(Succeed())
		}
		for _, name := range []string{apiSecretName, bindingSecret} {
			secret := &corev1.Secret{}
			if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, secret); err == nil {
				Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			}
		}
		cm := &corev1.ConfigMap{}
		if err := k8sClient.Get(ctx, types.NamespacedName{Name: codeConfigMap, Namespace: ns}, cm); err == nil {
			Expect(k8sClient.Delete(ctx, cm)).To(Succeed())
		}
	})

	Describe("Reconcile", func() {
		It("returns no error when the WorkerScript does not exist", func() {
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(&fakeWorkerScriptAPI{}))
			Expect(err).NotTo(HaveOccurred())
		})

		It("adds the finalizer on first reconcile and returns without calling CF", func() {
			createWorker(baseSpec(), nil, false)
			fake := &fakeWorkerScriptAPI{}
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(getWorker().Finalizers).To(ContainElement(reconciler.Finalizer))
			Expect(fake.calls).To(BeEmpty())
		})

		DescribeTable("sets Ready=False and retries later when credentials cannot be resolved",
			func(setup func(), reason string) {
				setup()
				createWorker(baseSpec(), nil, true)
				fake := &fakeWorkerScriptAPI{}
				result, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
				Expect(err).NotTo(HaveOccurred())
				Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
				Expect(fake.calls).To(BeEmpty())
				expectReady(metav1.ConditionFalse, reason)
			},
			Entry("account missing", func() {}, "AccountNotFound"),
			Entry("account not ready", func() { createAccount(false) }, "AccountNotReady"),
			Entry("API token Secret missing", func() { createAccount(true) }, "SecretNotFound"),
			Entry("token key missing", func() {
				createAccount(true)
				createSecret(apiSecretName, map[string][]byte{"WRONG_KEY": []byte("x")})
			}, "TokenKeyMissing"),
		)

		It("sets Ready=False InvalidToken when the CF client cannot be constructed", func() {
			readyEnv(nil)
			r := &WorkerScriptReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				NewWorkerScriptAPI: func(_ string) (WorkerScriptAPI, error) {
					return nil, errors.New("bad token")
				},
			}
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			expectReady(metav1.ConditionFalse, "InvalidToken")
		})

		It("uploads the script with every binding and records the upload", func() {
			readyEnv(nil)
			fake := syncedFake()
			result, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(Equal(reconcile.Result{}))

			// It lists first: a Worker with the name that it did not upload is not
			// its to replace.
			Expect(fake.calls).To(Equal([]string{"List", "Upload"}))
			Expect(fake.accountIDs).To(HaveEach(fakeAcctID))
			Expect(fake.uploads).To(HaveLen(1))
			Expect(fake.uploads[0]).To(Equal(fakeWorkerUpload{
				ScriptName:         scriptName,
				Script:             inlineCode,
				Module:             true,
				CompatibilityDate:  "2024-09-23",
				CompatibilityFlags: []string{"nodejs_compat"},
				Bindings: map[string]fakeWorkerBinding{
					"GREETING": {Type: "plain_text", Text: "hello"},
					"API_KEY":  {Type: "secret_text", Text: "s3cr3t-value"},
					"CACHE":    {Type: "kv_namespace", NamespaceID: "kv-123"},
					"BUCKET":   {Type: "r2_bucket", BucketName: "assets"},
				},
			}))

			ws := getWorker()
			Expect(ws.Spec.Format).To(Equal("module"), "API server should default format")
			Expect(ws.Status.CloudflareMetadata.Etag).To(Equal("etag-1"))
			Expect(ws.Status.CloudflareMetadata.ModifiedOn).To(Equal(uploadedAtStr))
			Expect(ws.Status.AppliedHash).To(HaveLen(64))
			expectReady(metav1.ConditionTrue, "Synced")

			statusJSON, marshalErr := json.Marshal(ws.Status)
			Expect(marshalErr).NotTo(HaveOccurred())
			Expect(string(statusJSON)).NotTo(ContainSubstring("s3cr3t-value"))
		})

		It("reads the script from a ConfigMap and uploads service-worker syntax", func() {
			createAccount(true)
			createSecret(apiSecretName, map[string][]byte{"CF_API_TOKEN": []byte("api-token")})
			Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: codeConfigMap, Namespace: ns},
				Data:       map[string]string{"worker.js": "addEventListener('fetch', () => {});"},
			})).To(Succeed())
			spec := baseSpec()
			spec.Script = nil
			spec.ScriptConfigMapRef = &cloudflarev1alpha1.WorkerKeyReference{Name: codeConfigMap, Key: "worker.js"}
			spec.Format = cloudflarev1alpha1.WorkerFormatServiceWorker
			spec.Bindings = nil
			createWorker(spec, nil, true)

			fake := syncedFake()
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.uploads).To(HaveLen(1))
			Expect(fake.uploads[0].Script).To(Equal("addEventListener('fetch', () => {});"))
			Expect(fake.uploads[0].Module).To(BeFalse())
			Expect(fake.uploads[0].Bindings).To(BeEmpty())
		})

		DescribeTable("reports a source it cannot resolve without calling CF",
			func(setup func() cloudflarev1alpha1.WorkerScriptSpec, reason string) {
				createAccount(true)
				createSecret(apiSecretName, map[string][]byte{"CF_API_TOKEN": []byte("api-token")})
				createWorker(setup(), nil, true)

				fake := &fakeWorkerScriptAPI{}
				result, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
				Expect(err).NotTo(HaveOccurred())
				Expect(result).To(Equal(reconcile.Result{}))
				Expect(fake.calls).To(BeEmpty())
				expectReady(metav1.ConditionFalse, reason)
			},
			Entry("ConfigMap missing", func() cloudflarev1alpha1.WorkerScriptSpec {
				spec := baseSpec()
				spec.Script = nil
				spec.ScriptConfigMapRef = &cloudflarev1alpha1.WorkerKeyReference{Name: codeConfigMap, Key: "worker.js"}
				return spec
			}, "ScriptConfigMapNotFound"),
			Entry("ConfigMap key missing", func() cloudflarev1alpha1.WorkerScriptSpec {
				Expect(k8sClient.Create(ctx, &corev1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{Name: codeConfigMap, Namespace: ns},
					Data:       map[string]string{"other.js": "x"},
				})).To(Succeed())
				spec := baseSpec()
				spec.Script = nil
				spec.ScriptConfigMapRef = &cloudflarev1alpha1.WorkerKeyReference{Name: codeConfigMap, Key: "worker.js"}
				return spec
			}, "ScriptKeyMissing"),
			Entry("binding Secret missing", baseSpec, "BindingSecretNotFound"),
			Entry("binding Secret key empty", func() cloudflarev1alpha1.WorkerScriptSpec {
				createSecret(bindingSecret, map[string][]byte{"api-key": {}})
				return baseSpec()
			}, "BindingSecretKeyMissing"),
			Entry("binding Secret is the account's token Secret", func() cloudflarev1alpha1.WorkerScriptSpec {
				spec := baseSpec()
				spec.Bindings[1].SecretKeyRef = &cloudflarev1alpha1.WorkerKeyReference{Name: apiSecretName, Key: "CF_API_TOKEN"}
				return spec
			}, "BindingSecretNotAllowed"),
		)

		It("does not upload again when Cloudflare still has the last upload", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())

			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload", "List"}))
			expectReady(metav1.ConditionTrue, "Synced")

			By("going on managing it once the creating mark is gone, as a Worker it uploaded")
			Expect(getWorker().Annotations).NotTo(HaveKey(reconciler.CreatingAnnotation))
			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload", "List", "List"}))
			expectReady(metav1.ConditionTrue, "Synced")
		})

		It("schedules a drift check after a sync, once the manager sets an interval", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			expectDriftCheck(func() (reconcile.Result, error) { return reconcileWorker(r) })
			Expect(fake.calls).To(Equal([]string{"List", "Upload", "List"}))
		})

		DescribeTable("uploads again when the Worker changed outside kflare",
			func(workers []workerScriptObject) {
				readyEnv(nil)
				fake := syncedFake()
				r := reconcilerWithFakeWorkerScriptAPI(fake)
				_, err := reconcileWorker(r)
				Expect(err).NotTo(HaveOccurred())

				fake.workers = workers
				fake.uploadResp = uploadResp("etag-1", uploadedAt.Add(time.Minute))
				before := corrections("WorkerScript")
				_, err = reconcileWorker(r)
				Expect(err).NotTo(HaveOccurred())
				// A deleted Worker is looked for again before its upload, with one more
				// read.
				Expect(fake.uploads).To(HaveLen(2), "the Worker is uploaded again")
				Expect(getWorker().Status.CloudflareMetadata.ModifiedOn).To(Equal("2026-10-03T02:14:10.984591Z"))
				Expect(corrections("WorkerScript")).To(Equal(before + 1))
			},
			Entry("modified (for example a binding edited in the dashboard)", []workerScriptObject{
				{ID: scriptName, Etag: "etag-1", ModifiedOn: uploadedAt.Add(30 * time.Second)},
			}),
			Entry("deleted", []workerScriptObject{{ID: "some-other-worker", ModifiedOn: uploadedAt}}),
		)

		It("uploads again when the spec changes", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			firstHash := getWorker().Status.AppliedHash
			before := corrections("WorkerScript")

			ws := getWorker()
			ws.Spec.Bindings[0].Text = new("changed")
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())

			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload", "List", "Upload"}))
			Expect(fake.uploads[1].Bindings["GREETING"]).To(Equal(fakeWorkerBinding{Type: "plain_text", Text: "changed"}))
			Expect(getWorker().Status.AppliedHash).NotTo(Equal(firstHash))
			Expect(corrections("WorkerScript")).To(Equal(before), "a changed spec is no drift")
		})

		It("uploads again when a bound Secret changes", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())

			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: bindingSecret, Namespace: ns}, secret)).To(Succeed())
			secret.Data["api-key"] = []byte("rotated-value")
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			before := corrections("WorkerScript")

			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload", "List", "Upload"}))
			Expect(fake.uploads[1].Bindings["API_KEY"]).To(Equal(fakeWorkerBinding{Type: "secret_text", Text: "rotated-value"}))
			Expect(corrections("WorkerScript")).To(Equal(before),
				"a new Secret value changed nothing in Cloudflare, and is no drift")
		})

		// otherWorker is a Worker with the WorkerScript's name that kflare did
		// not upload.
		otherWorker := []workerScriptObject{{ID: scriptName, Etag: "etag-0", ModifiedOn: uploadedAt.Add(-time.Hour)}}

		It("reports AlreadyExists for a Worker with its name without an adoption policy, and leaves it alone", func() {
			readyEnv(nil)
			fake := syncedFake()
			fake.workers = otherWorker
			result, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(result.RequeueAfter).To(Equal(credentialsRetryInterval))
			Expect(fake.calls).To(Equal([]string{"List"}))
			expectReady(metav1.ConditionFalse, "AlreadyExists")
			Expect(getWorker().Status.CloudflareMetadata.ModifiedOn).To(BeEmpty())
		})

		It("reports ObserveNotSupported for an observed WorkerScript, and calls Cloudflare for nothing", func() {
			// What it compares is the hash of its own last upload, which says
			// nothing of a Worker kflare did not upload.
			readyEnv(observeAnnotation)
			fake := syncedFake()
			fake.workers = otherWorker
			result, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(result).To(BeZero())
			Expect(fake.calls).To(BeEmpty())
			expectReady(metav1.ConditionFalse, reasonObserveNotSupported)

			By("leaving the Worker, with a Warning Event, when deleted")
			recorder := events.NewFakeRecorder(10)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			startDeletion()
			_, err = reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			expectWorkerGone()
			Expect(fake.calls).To(BeEmpty())
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonObserveNotSupported),
				ContainSubstring("stays in Cloudflare"))))
		})

		It("replaces a Worker with its name with the adopt policy, and records the adoption", func() {
			readyEnv(map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
			fake := syncedFake()
			fake.workers = otherWorker
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload"}))
			Expect(getWorker().Annotations).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
			Expect(getWorker().Status.CloudflareMetadata.ModifiedOn).To(Equal(uploadedAtStr))
			expectReady(metav1.ConditionTrue, "Synced")
		})

		It("reports NotFound with the adopt policy when the account has no Worker with its name", func() {
			readyEnv(map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
			fake := syncedFake()
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List"}))
			expectReady(metav1.ConditionFalse, "NotFound")
		})

		It("marks the Worker it is about to upload, and finds it on the next reconcile as its own", func() {
			readyEnv(nil)
			fake := syncedFake()
			fake.uploadErr = errors.New("lost response")
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).To(HaveOccurred())
			Expect(getWorker().Annotations).To(HaveKeyWithValue(reconciler.CreatingAnnotation, scriptName))

			By("uploading over the Worker the lost upload stored, without an adoption policy")
			fake = syncedFake()
			fake.workers = otherWorker
			_, err = reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.calls).To(Equal([]string{"List", "Upload"}))
			expectReady(metav1.ConditionTrue, "Synced")
			Expect(getWorker().Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation))

			By("dropping the mark once status records the upload")
			_, err = reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(getWorker().Annotations).NotTo(HaveKey(reconciler.CreatingAnnotation))
		})

		It("goes on managing the Worker of a WorkerScript from an earlier release, without a claim or a scriptName", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())

			// What an earlier release leaves: the hash and the modification time,
			// but no claim and no scriptName.
			ws := getWorker()
			delete(ws.Labels, cloudflarev1alpha1.WorkerScriptIDLabel)
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())
			ws.Status.CloudflareMetadata.ScriptName = ""
			Expect(k8sClient.Status().Update(ctx, ws)).To(Succeed())

			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			expectReady(metav1.ConditionTrue, "Synced")
			Expect(fake.uploads).To(HaveLen(1), "the upgrade uploads nothing")
			Expect(getWorker().Labels).To(HaveKeyWithValue(cloudflarev1alpha1.WorkerScriptIDLabel, scriptName))
			Expect(getWorker().Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			Expect(getWorker().Status.CloudflareMetadata.ScriptName).To(BeEmpty(), "set by its next upload")
		})

		It("uploads a Worker deleted outside kflare again as its own with adopt-or-create", func() {
			readyEnv(map[string]string{
				reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdoptOrCreate,
				reconciler.AdoptedAnnotation:        "true",
			})
			setUploadedStatus(uploadedAtStr)
			fake := syncedFake()
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.uploads).To(HaveLen(1))
			Expect(getWorker().Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation), "kflare uploaded this one")
		})

		DescribeTable("classifies Cloudflare API errors",
			func(alreadyUploaded bool, mutate func(*fakeWorkerScriptAPI), reason string, expectErr bool) {
				readyEnv(nil)
				fake := syncedFake()
				r := reconcilerWithFakeWorkerScriptAPI(fake)
				if alreadyUploaded {
					_, err := reconcileWorker(r)
					Expect(err).NotTo(HaveOccurred())
				}
				mutate(fake)
				_, err := reconcileWorker(r)
				if expectErr {
					Expect(err).To(HaveOccurred())
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
				expectReady(metav1.ConditionFalse, reason)
			},
			Entry("terminal upload error", false, func(f *fakeWorkerScriptAPI) { f.uploadErr = terminalErr() }, "TerminalError", false),
			Entry("retryable list error", true, func(f *fakeWorkerScriptAPI) { f.listErr = errors.New("upstream timeout") }, "APIError", true),
		)
	})

	Describe("Deletion", func() {
		It("deletes an adopted Worker with deletion-policy=delete", func() {
			readyEnv(map[string]string{reconciler.AdoptedAnnotation: "true", deletionPolicy: "delete"})
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			fake := &fakeWorkerScriptAPI{}
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletes).To(Equal([]string{scriptName}))
			expectWorkerGone()
		})

		It("hands its Worker to the WorkerScript that replaces it, which uploads it in place", func() {
			readyEnv(nil)
			fake := syncedFake()
			r := reconcilerWithFakeWorkerScriptAPI(fake)
			_, err := reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			expectReady(metav1.ConditionTrue, "Synced")
			renamedKey := types.NamespacedName{Name: wsName + "-renamed", Namespace: ns}
			renamed := &cloudflarev1alpha1.WorkerScript{
				ObjectMeta: metav1.ObjectMeta{Name: renamedKey.Name, Namespace: ns, Finalizers: []string{reconciler.Finalizer}},
				Spec:       baseSpec(),
			}
			Expect(k8sClient.Create(ctx, renamed)).To(Succeed())
			DeferCleanup(func() { forceDelete(ctx, &cloudflarev1alpha1.WorkerScript{}, renamedKey) })
			reconcileRenamed := func() *cloudflarev1alpha1.WorkerScript {
				GinkgoHelper()
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: renamedKey})
				Expect(err).NotTo(HaveOccurred())
				Expect(k8sClient.Get(ctx, renamedKey, renamed)).To(Succeed())
				return renamed
			}
			Expect(meta.FindStatusCondition(reconcileRenamed().Status.Conditions, cloudflarev1alpha1.ConditionReady).Reason).
				To(Equal(reasonNameConflict))

			startDeletion()
			_, err = reconcileWorker(r)
			Expect(err).NotTo(HaveOccurred())
			expectWorkerGone()
			Expect(fake.deletes).To(BeEmpty(), "the Worker is not deleted")
			Expect(k8sClient.Get(ctx, renamedKey, renamed)).To(Succeed())
			Expect(renamed.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.WorkerScriptIDLabel, scriptName))

			By("uploading the Worker again as its own, with no moment without it")
			Expect(meta.IsStatusConditionTrue(reconcileRenamed().Status.Conditions, cloudflarev1alpha1.ConditionReady)).
				To(BeTrue())
			Expect(renamed.Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation))
			Expect(fake.uploads).To(HaveLen(2))
			Expect(fake.deletes).To(BeEmpty())

			By("deleting the Worker with the WorkerScript that took it")
			Expect(k8sClient.Delete(ctx, renamed)).To(Succeed())
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: renamedKey})
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletes).To(Equal([]string{scriptName}))
		})

		It("deletes the Worker from Cloudflare and removes the finalizer", func() {
			readyEnv(nil)
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			fake := &fakeWorkerScriptAPI{}
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletes).To(Equal([]string{scriptName}))
			Expect(fake.accountIDs).To(HaveEach(fakeAcctID))
			expectWorkerGone()
		})

		// Whoever may edit a WorkerScript may write its claim label (#232).
		setClaim := func(name string) {
			ws := getWorker()
			ws.Labels = map[string]string{cloudflarev1alpha1.WorkerScriptIDLabel: name}
			Expect(k8sClient.Update(ctx, ws)).To(Succeed())
		}

		It("deletes the Worker its claim names when no status recorded it", func() {
			readyEnv(nil)
			setClaim(scriptName)
			startDeletion()

			fake := &fakeWorkerScriptAPI{workers: []workerScriptObject{{ID: scriptName}}}
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletes).To(Equal([]string{scriptName}))
			expectWorkerGone()
		})

		It("leaves a Worker of another name that only its claim label names, with a Warning Event", func() {
			recorder := events.NewFakeRecorder(10)
			SetEventRecorder(recorder)
			DeferCleanup(func() { SetEventRecorder(nil) })
			readyEnv(nil)
			setClaim("another-worker")
			startDeletion()

			fake := &fakeWorkerScriptAPI{workers: []workerScriptObject{{ID: scriptName}, {ID: "another-worker"}}}
			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
			Expect(err).NotTo(HaveOccurred())
			Expect(fake.deletes).To(BeEmpty())
			expectWorkerGone()
			Expect(recorder.Events).To(Receive(And(ContainSubstring("Warning "+reasonNameConflict),
				ContainSubstring("Worker another-worker"), ContainSubstring("stays in Cloudflare"))))
		})

		DescribeTable("skips Cloudflare and removes the finalizer",
			func(annotations map[string]string, uploaded bool) {
				readyEnv(annotations)
				if uploaded {
					setUploadedStatus(uploadedAtStr)
				}
				startDeletion()

				fake := &fakeWorkerScriptAPI{}
				_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(fake))
				Expect(err).NotTo(HaveOccurred())
				Expect(fake.calls).To(BeEmpty())
				expectWorkerGone()
			},
			Entry("deletion-policy=retain", map[string]string{deletionPolicy: "retain"}, true),
			Entry("never uploaded by kflare", nil, false),
			Entry("an adopted Worker", map[string]string{reconciler.AdoptedAnnotation: "true"}, true),
		)

		It("treats a Worker already gone from Cloudflare as deleted", func() {
			readyEnv(nil)
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(&fakeWorkerScriptAPI{deleteErr: notFoundErr()}))
			Expect(err).NotTo(HaveOccurred())
			expectWorkerGone()
		})

		It("keeps the finalizer and returns the error when the delete fails", func() {
			readyEnv(nil)
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(&fakeWorkerScriptAPI{deleteErr: errors.New("cloudflare API unavailable")}))
			Expect(err).To(MatchError("cloudflare API unavailable"))
			Expect(getWorker().Finalizers).To(ContainElement(reconciler.Finalizer))
		})

		It("returns an error when the account cannot be resolved", func() {
			createWorker(baseSpec(), nil, true)
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			_, err := reconcileWorker(reconcilerWithFakeWorkerScriptAPI(&fakeWorkerScriptAPI{}))
			Expect(err).To(MatchError(ContainSubstring("not found")))
			Expect(getWorker().Finalizers).To(ContainElement(reconciler.Finalizer))
		})

		It("returns an error when the CF client cannot be constructed", func() {
			readyEnv(nil)
			setUploadedStatus(uploadedAtStr)
			startDeletion()

			r := &WorkerScriptReconciler{
				Client: k8sClient,
				Scheme: k8sClient.Scheme(),
				NewWorkerScriptAPI: func(_ string) (WorkerScriptAPI, error) {
					return nil, errors.New("bad token")
				},
			}
			_, err := reconcileWorker(r)
			Expect(err).To(MatchError("bad token"))
			Expect(getWorker().Finalizers).To(ContainElement(reconciler.Finalizer))
		})
	})

	Describe("Validation", func() {
		create := func(mutate func(*cloudflarev1alpha1.WorkerScriptSpec)) error {
			spec := baseSpec()
			mutate(&spec)
			return k8sClient.Create(ctx, &cloudflarev1alpha1.WorkerScript{
				ObjectMeta: metav1.ObjectMeta{Name: wsName, Namespace: ns},
				Spec:       spec,
			})
		}

		const oneSource = "exactly one of text, secretKeyRef, kvNamespaceRef, namespaceID, r2BucketRef or bucketName"
		const typeMismatch = "type must match the source"

		DescribeTable("rejects invalid specs",
			func(mutate func(*cloudflarev1alpha1.WorkerScriptSpec), message string) {
				Expect(create(mutate)).To(MatchError(ContainSubstring(message)))
			},
			Entry("both script and scriptConfigMapRef", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.ScriptConfigMapRef = &cloudflarev1alpha1.WorkerKeyReference{Name: "cm", Key: "k"}
			}, "exactly one of script or scriptConfigMapRef"),
			Entry("neither script nor scriptConfigMapRef", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Script = nil
			}, "exactly one of script or scriptConfigMapRef"),
			Entry("a binding with two sources", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0].KVNamespaceID = new("kv")
			}, oneSource),
			Entry("a binding with both kvNamespaceRef and namespaceID", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[2].KVNamespaceRef = &corev1.LocalObjectReference{Name: "kv"}
			}, oneSource),
			Entry("a binding with both r2BucketRef and bucketName", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[3].R2BucketRef = &corev1.LocalObjectReference{Name: "bucket"}
			}, oneSource),
			Entry("a binding with no source", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0].Text = nil
			}, oneSource),
			Entry("a type the API does not have", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0].Type = "queue"
			}, "Unsupported value"),
			Entry("plain_text on a secret", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[1].Type = "plain_text"
			}, typeMismatch),
			Entry("secret_text on a text", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0].Type = "secret_text"
			}, typeMismatch),
			Entry("kv_namespace on a bucket", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[3].Type = "kv_namespace"
			}, typeMismatch),
			Entry("r2_bucket on a namespace", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[2].Type = "r2_bucket"
			}, typeMismatch),
			Entry("duplicate binding names", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[1].Name = s.Bindings[0].Name
			}, "Duplicate value"),
			Entry("an invalid script name", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Name = "Not_Valid"
			}, "spec.name"),
		)

		DescribeTable("refuses a binding that sets a field and its deprecated name, with that message alone",
			func(mutate func(*cloudflarev1alpha1.WorkerScriptSpec), message string) {
				err := create(mutate)
				Expect(err).To(MatchError(ContainSubstring(message)))
				Expect(err).NotTo(MatchError(ContainSubstring(oneSource)), "the two names are one source")
			},
			Entry("text", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0].PlainText = new("hello")
			}, "set text only: plainText is its deprecated name"),
			Entry("namespaceID", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[2].KVNamespaceID = new("kv-123")
			}, "set namespaceID only: kvNamespaceID is its deprecated name"),
			Entry("bucketName", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[3].R2BucketName = new("assets")
			}, "set bucketName only: r2BucketName is its deprecated name"),
		)

		DescribeTable("accepts the type of each source, and the deprecated names",
			func(mutate func(*cloudflarev1alpha1.WorkerScriptSpec)) {
				Expect(create(mutate)).To(Succeed())
			},
			Entry("the API's names, with their types", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				for i, t := range []string{"plain_text", "secret_text", "kv_namespace", "r2_bucket"} {
					s.Bindings[i].Type = t
				}
			}),
			Entry("the deprecated names, with their types", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[0] = cloudflarev1alpha1.WorkerBinding{Name: "GREETING", Type: "plain_text", PlainText: new("hello")}
				s.Bindings[2] = cloudflarev1alpha1.WorkerBinding{Name: "CACHE", Type: "kv_namespace", KVNamespaceID: new("kv")}
				s.Bindings[3] = cloudflarev1alpha1.WorkerBinding{Name: "BUCKET", Type: "r2_bucket", R2BucketName: new("b")}
			}),
			Entry("references, with their types", func(s *cloudflarev1alpha1.WorkerScriptSpec) {
				s.Bindings[2] = cloudflarev1alpha1.WorkerBinding{Name: "CACHE", Type: "kv_namespace",
					KVNamespaceRef: &corev1.LocalObjectReference{Name: "kv"}}
				s.Bindings[3] = cloudflarev1alpha1.WorkerBinding{Name: "BUCKET", Type: "r2_bucket",
					R2BucketRef: &corev1.LocalObjectReference{Name: "bucket"}}
			}),
		)

		It("rejects changing spec.name", func() {
			createWorker(baseSpec(), nil, false)
			ws := getWorker()
			ws.Spec.Name = "renamed"
			Expect(k8sClient.Update(ctx, ws)).To(MatchError(ContainSubstring("name is immutable")))
		})

		It("rejects changing spec.accountRef", func() {
			createWorker(baseSpec(), nil, false)
			ws := getWorker()
			ws.Spec.AccountRef.Name = "other-account"
			Expect(k8sClient.Update(ctx, ws)).To(MatchError(ContainSubstring("accountRef is immutable")))
		})
	})
})
