/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/workers"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
)

var _ = Describe("defaultWorkerScriptAPI", func() {
	It("returns an error for an empty token", func() {
		_, err := defaultWorkerScriptAPI("")
		Expect(err).To(HaveOccurred())
	})

	It("returns a client satisfying WorkerScriptAPI for a non-empty token", func() {
		api, err := defaultWorkerScriptAPI("any-token-value")
		Expect(err).NotTo(HaveOccurred())
		Expect(api).To(BeAssignableToTypeOf(&workerScriptService{}))
	})

	It("is used when NewWorkerScriptAPI is nil", func() {
		r := &WorkerScriptReconciler{}
		_, err := r.crud().newAPI("")
		Expect(err).To(HaveOccurred())
	})
})

var _ = Describe("desiredUpload", func() {
	It("uploads as an ES module when format is empty", func() {
		ws := &cloudflarev1alpha1.WorkerScript{Spec: cloudflarev1alpha1.WorkerScriptSpec{
			WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
				Name:   "no-format",
				Script: new("export default {};"),
			},
		}}
		refs := map[string]string{}
		Expect(resolveWorkerUpload(context.Background(), nil, ws, refs)).To(BeNil())
		upload, err := readWorkerUpload(ws.Spec.Name, workerUpload(ws, refs))
		Expect(err).NotTo(HaveOccurred())
		Expect(upload.Module).To(BeTrue())
		Expect(refs[workerHashValue]).To(HaveLen(64))
	})
})

// A Worker's upload as cloudflare-go v7 sends it to a stand-in for Cloudflare:
// the multipart framing, which the fake above reads only through v7's types.
var _ = Describe("a Worker's upload on the wire", func() {
	type part struct{ name, filename, contentType, body string }

	// upload sends ws's upload, refs already resolved, and returns the request's
	// method, path and parts.
	upload := func(ws *cloudflarev1alpha1.WorkerScript, refs map[string]string) (string, string, []part) {
		var method, path string
		var parts []part
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			method, path = r.Method, r.URL.Path
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			Expect(err).NotTo(HaveOccurred())
			reader := multipart.NewReader(r.Body, params["boundary"])
			for {
				p, err := reader.NextPart()
				if err == io.EOF {
					break
				}
				Expect(err).NotTo(HaveOccurred())
				body, err := io.ReadAll(p)
				Expect(err).NotTo(HaveOccurred())
				parts = append(parts, part{p.FormName(), p.FileName(), p.Header.Get("Content-Type"), string(body)})
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"success":true,"errors":[],"messages":[],"result":{"id":"w","etag":"e"}}`)
		}))
		DeferCleanup(server.Close)
		client, err := cfpkg.New("token")
		Expect(err).NotTo(HaveOccurred())
		api := &workerScriptService{ScriptService: workers.NewScriptService(
			append(client.V7Options(), option.WithBaseURL(server.URL+"/"))...)}
		_, err = uploadWorker(context.Background(), api, "acct", ws, refs)
		Expect(err).NotTo(HaveOccurred())
		return method, path, parts
	}
	worker := func(format string, bindings ...cloudflarev1alpha1.WorkerBinding) *cloudflarev1alpha1.WorkerScript {
		return &cloudflarev1alpha1.WorkerScript{Spec: cloudflarev1alpha1.WorkerScriptSpec{
			WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{Name: "w", Format: format,
				CompatibilityDate: "2024-09-23", Bindings: bindings}}}
	}

	It("puts a module and its metadata to the script's name, as v0.119 did", func() {
		ws := worker(cloudflarev1alpha1.WorkerFormatModule,
			cloudflarev1alpha1.WorkerBinding{Name: "GREETING", PlainText: new("hi")},
			cloudflarev1alpha1.WorkerBinding{Name: "ASSETS", R2BucketRef: &corev1.LocalObjectReference{Name: "b"}})
		refs := map[string]string{workerScriptValue: "export default {}", workerFormatValue: "module",
			workerBindingValue("GREETING"): "hi", workerBindingValue("ASSETS"): "bucket",
			workerBindingJurisdiction("ASSETS"): "eu"}
		method, path, parts := upload(ws, refs)
		Expect(method + " " + path).To(Equal("PUT /accounts/acct/workers/scripts/w"))
		Expect(parts).To(HaveLen(2))
		Expect(parts[0].name).To(Equal("metadata"))
		Expect(parts[0].contentType).To(Equal("application/json"))
		Expect(parts[0].body).To(MatchJSON(`{"main_module":"worker.mjs","compatibility_date":"2024-09-23",
			"bindings":[{"name":"GREETING","type":"plain_text","text":"hi"},
				{"name":"ASSETS","type":"r2_bucket","bucket_name":"bucket","jurisdiction":"eu"}]}`))
		Expect(parts[1]).To(Equal(part{name: "worker.mjs", filename: "worker.mjs",
			contentType: "application/javascript+module", body: "export default {}"}))
	})

	It("sends a service worker as the body part, without bindings", func() {
		ws := worker(cloudflarev1alpha1.WorkerFormatServiceWorker)
		_, _, parts := upload(ws, map[string]string{workerScriptValue: "addEventListener()",
			workerFormatValue: "serviceWorker"})
		Expect(parts).To(HaveLen(2))
		Expect(parts[0].body).To(MatchJSON(`{"body_part":"script","compatibility_date":"2024-09-23",
			"bindings":[]}`))
		Expect(parts[1]).To(Equal(part{name: "script", contentType: "application/javascript",
			body: "addEventListener()"}))
	})
})

var _ = Describe("formatModifiedOn", func() {
	It("keeps sub-second precision and normalises to UTC", func() {
		t := time.Date(2026, 10, 2, 22, 13, 10, 984591000, time.FixedZone("EDT", -4*3600))
		Expect(formatModifiedOn(t)).To(Equal("2026-10-03T02:13:10.984591Z"))
	})
})

var _ = Describe("WorkerScriptReconciler reconcileDelete (no finalizer)", func() {
	It("returns no error when the Worker has no finalizer", func() {
		ws := &cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: "no-finalizer-worker", Namespace: "default"},
		}
		r := &WorkerScriptReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		result, err := r.crud().reconcileDelete(context.Background(), ws)
		Expect(err).NotTo(HaveOccurred())
		Expect(result).To(Equal(ctrl.Result{}))
	})
})

var _ = Describe("WorkerScriptReconciler SetupWithManager", func() {
	It("registers without error, and reads past the manager's cache with its API reader", func() {
		mgr, err := manager.New(cfg, manager.Options{})
		Expect(err).NotTo(HaveOccurred())

		r := &WorkerScriptReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
		Expect(r.SetupWithManager(mgr)).To(Succeed())
		Expect(r.crud().apiReader).To(BeIdenticalTo(mgr.GetAPIReader()))
	})

	It("reads the API server through its client without a manager", func() {
		r := &WorkerScriptReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		Expect(r.crud().apiReader).To(BeIdenticalTo(k8sClient))
	})
})

var _ = Describe("WorkerScriptReconciler watch mappings", func() {
	const ns = "default"
	ctx := context.Background()
	r := func() *WorkerScriptReconciler {
		return &WorkerScriptReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	}

	It("returns nil when the list fails", func() {
		cancelCtx, cancel := context.WithCancel(context.Background())
		cancel()
		Expect(r().crud().resourcesForAccount(cancelCtx, &cloudflarev1alpha1.CloudflareAccount{})).To(BeNil())
	})

	Context("with one Worker reading code from a ConfigMap and one with a secret binding", func() {
		BeforeEach(func() {
			Expect(k8sClient.Create(ctx, &cloudflarev1alpha1.WorkerScript{
				ObjectMeta: metav1.ObjectMeta{Name: "wm-from-configmap", Namespace: ns},
				Spec: cloudflarev1alpha1.WorkerScriptSpec{
					AccountRef: corev1.LocalObjectReference{Name: "wm-account-a"},
					WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
						Name:               "wm-from-configmap",
						ScriptConfigMapRef: &cloudflarev1alpha1.WorkerKeyReference{Name: "wm-code", Key: "worker.js"},
					},
				},
			})).To(Succeed())
			Expect(k8sClient.Create(ctx, &cloudflarev1alpha1.WorkerScript{
				ObjectMeta: metav1.ObjectMeta{Name: "wm-with-secret", Namespace: ns},
				Spec: cloudflarev1alpha1.WorkerScriptSpec{
					AccountRef: corev1.LocalObjectReference{Name: "wm-account-b"},
					WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
						Name:   "wm-with-secret",
						Script: new("export default {};"),
						Bindings: []cloudflarev1alpha1.WorkerBinding{
							{Name: "PLAIN", PlainText: new("x")},
							{Name: "KEY", SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{Name: "wm-secret", Key: "k"}},
						},
					},
				},
			})).To(Succeed())
		})

		AfterEach(func() {
			for _, name := range []string{"wm-from-configmap", "wm-with-secret"} {
				ws := &cloudflarev1alpha1.WorkerScript{}
				if err := k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, ws); err == nil {
					_ = k8sClient.Delete(ctx, ws)
				}
			}
		})

		request := func(name string) types.NamespacedName {
			return types.NamespacedName{Name: name, Namespace: ns}
		}

		It("maps a ConfigMap to the Workers reading code from it, in its namespace only", func() {
			reqs := r().workersForConfigMap(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "wm-code", Namespace: ns}})
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].NamespacedName).To(Equal(request("wm-from-configmap")))

			elsewhere := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "wm-code", Namespace: "kube-system"}}
			Expect(r().workersForConfigMap(ctx, elsewhere)).To(BeEmpty())
		})

		It("maps a Secret to the Workers with a binding read from it", func() {
			reqs := r().workersForSecret(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "wm-secret", Namespace: ns}})
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].NamespacedName).To(Equal(request("wm-with-secret")))

			Expect(r().workersForSecret(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unused", Namespace: ns}})).To(BeEmpty())
		})

		It("maps a CloudflareAccount to the Workers that reference it", func() {
			reqs := r().crud().resourcesForAccount(ctx, &cloudflarev1alpha1.CloudflareAccount{ObjectMeta: metav1.ObjectMeta{Name: "wm-account-b"}})
			Expect(reqs).To(HaveLen(1))
			Expect(reqs[0].NamespacedName).To(Equal(request("wm-with-secret")))
		})
	})
})
