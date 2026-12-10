/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"net/http"

	"github.com/cloudflare/cloudflare-go/v7/custom_hostnames"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

// The values Cloudflare fills in for what a custom hostname's ssl object
// leaves unset, in the fake.
const (
	fakeCustomHostnameBundleMethod  = custom_hostnames.BundleMethodUbiquitous
	fakeCustomHostnameCA            = shared.CertificateCAGoogle
	fakeCustomHostnameMinTLSVersion = custom_hostnames.CustomHostnameGetResponseSSLSettingsMinTLSVersion1_0
)

// fakeCustomHostnameActive gives a custom hostname what Cloudflare reports of
// one it has activated, with its certificate: the fake's objects start so, as
// a hostname whose owner had its records in place already (pre-validated),
// for the shared specs, which expect a resource to be ready after a sync. The
// CustomHostname specs below start them pending (pendingCustomHostnameAPI).
func fakeCustomHostnameActive(object *custom_hostnames.CustomHostnameGetResponse) {
	object.Status = custom_hostnames.CustomHostnameGetResponseStatusActive
	object.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusActive
	object.SSL.ID = "certificate-" + object.ID
	object.OwnershipVerification = custom_hostnames.CustomHostnameGetResponseOwnershipVerification{
		Type:  custom_hostnames.CustomHostnameGetResponseOwnershipVerificationTypeTXT,
		Name:  "_cf-custom-hostname." + object.Hostname,
		Value: "ownership-" + object.ID,
	}
	object.OwnershipVerificationHTTP = custom_hostnames.CustomHostnameGetResponseOwnershipVerificationHTTP{
		HTTPURL:  "http://" + object.Hostname + "/.well-known/cf-custom-hostname-challenge/" + object.ID,
		HTTPBody: "ownership-" + object.ID,
	}
	object.SSL.ValidationRecords, object.SSL.ValidationErrors, object.VerificationErrors = nil, nil, nil
}

// fakeCustomHostnameSeed gives a seeded custom hostname the certificate the
// sample asks for, with what Cloudflare fills in.
func fakeCustomHostnameSeed(object *custom_hostnames.CustomHostnameGetResponse) {
	object.SSL = custom_hostnames.CustomHostnameGetResponseSSL{
		Method:               custom_hostnames.DCVMethodTXT,
		Type:                 custom_hostnames.DomainValidationTypeDv,
		BundleMethod:         fakeCustomHostnameBundleMethod,
		CertificateAuthority: fakeCustomHostnameCA,
		Settings: custom_hostnames.CustomHostnameGetResponseSSLSettings{
			MinTLSVersion: custom_hostnames.CustomHostnameGetResponseSSLSettingsMinTLSVersion1_2,
		},
	}
	fakeCustomHostnameActive(object)
}

// fakeCustomHostnameNewBody stores the certificate a new custom hostname asks
// for, as Cloudflare would: what the ssl object leaves unset at Cloudflare's
// values.
func fakeCustomHostnameNewBody(object *custom_hostnames.CustomHostnameGetResponse,
	body custom_hostnames.CustomHostnameNewParams) {
	ExpectWithOffset(1, body.SSL.Present).To(BeTrue(), "a new custom hostname asks for its certificate")
	object.CustomOriginSNI = body.CustomOriginSNI.Value
	ssl := body.SSL.Value
	ExpectWithOffset(1, ssl.Type.Value).To(Equal(custom_hostnames.DomainValidationTypeDv))
	object.SSL = custom_hostnames.CustomHostnameGetResponseSSL{
		Method:               ssl.Method.Value,
		Type:                 ssl.Type.Value,
		BundleMethod:         fakeCustomHostnameBundleMethod,
		CertificateAuthority: fakeCustomHostnameCA,
		Settings: custom_hostnames.CustomHostnameGetResponseSSLSettings{
			MinTLSVersion: fakeCustomHostnameMinTLSVersion,
		},
	}
	settings := ssl.Settings.Value
	fakeCustomHostnameSSLWrite{
		bundleMethod:  sentParam(ssl.BundleMethod.Value, ssl.BundleMethod.Present),
		ca:            sentParam(ssl.CertificateAuthority.Value, ssl.CertificateAuthority.Present),
		minTLSVersion: sentParam(settings.MinTLSVersion.Value, settings.MinTLSVersion.Present),
		http2:         sentParam(settings.HTTP2.Value, settings.HTTP2.Present),
		tls13:         sentParam(settings.TLS1_3.Value, settings.TLS1_3.Present),
		earlyHints:    sentParam(settings.EarlyHints.Value, settings.EarlyHints.Present),
	}.store(&object.SSL)
	fakeCustomHostnameActive(object)
}

// fakeCustomHostnameEditBody stores a change of the certificate. kflare sends
// the ssl object alone, never with a change of the origin, as Cloudflare
// validates the certificate again on any ssl object it is sent.
func fakeCustomHostnameEditBody(object *custom_hostnames.CustomHostnameGetResponse,
	body custom_hostnames.CustomHostnameEditParams) {
	if !body.SSL.Present {
		if body.CustomOriginSNI.Present {
			object.CustomOriginSNI = body.CustomOriginSNI.Value
		}
		return
	}
	ExpectWithOffset(1, body.CustomOriginServer.Present || body.CustomOriginSNI.Present).To(BeFalse(),
		"the ssl object is sent alone")
	ssl := body.SSL.Value
	ExpectWithOffset(1, ssl.Type.Value).To(Equal(custom_hostnames.DomainValidationTypeDv))
	if ssl.Method.Present {
		object.SSL.Method = ssl.Method.Value
	}
	settings := ssl.Settings.Value
	fakeCustomHostnameSSLWrite{
		bundleMethod:  sentParam(ssl.BundleMethod.Value, ssl.BundleMethod.Present),
		ca:            sentParam(ssl.CertificateAuthority.Value, ssl.CertificateAuthority.Present),
		minTLSVersion: sentParam(settings.MinTLSVersion.Value, settings.MinTLSVersion.Present),
		http2:         sentParam(settings.HTTP2.Value, settings.HTTP2.Present),
		tls13:         sentParam(settings.TLS1_3.Value, settings.TLS1_3.Present),
		earlyHints:    sentParam(settings.EarlyHints.Value, settings.EarlyHints.Present),
	}.store(&object.SSL)
}

// fakeCustomHostnameSSLWrite is what an ssl object sets of what Cloudflare
// fills in: "" where it sets nothing, as kflare never sends an empty value.
type fakeCustomHostnameSSLWrite struct {
	bundleMethod, ca, minTLSVersion, http2, tls13, earlyHints string
}

// sentParam returns a param's value as Cloudflare receives it: "" when it is not
// present, as cloudflare-go v7 then leaves it out.
func sentParam[T ~string](value T, present bool) string {
	if !present {
		return ""
	}
	return string(value)
}

// store writes what the ssl object sets to the stored certificate.
func (w fakeCustomHostnameSSLWrite) store(stored *custom_hostnames.CustomHostnameGetResponseSSL) {
	if w.bundleMethod != "" {
		stored.BundleMethod = custom_hostnames.BundleMethod(w.bundleMethod)
	}
	if w.ca != "" {
		stored.CertificateAuthority = shared.CertificateCA(w.ca)
	}
	settings := &stored.Settings
	if w.minTLSVersion != "" {
		settings.MinTLSVersion = custom_hostnames.CustomHostnameGetResponseSSLSettingsMinTLSVersion(w.minTLSVersion)
	}
	if w.http2 != "" {
		settings.HTTP2 = custom_hostnames.CustomHostnameGetResponseSSLSettingsHTTP2(w.http2)
	}
	if w.tls13 != "" {
		settings.TLS1_3 = custom_hostnames.CustomHostnameGetResponseSSLSettingsTLS1_3(w.tls13)
	}
	if w.earlyHints != "" {
		settings.EarlyHints = custom_hostnames.CustomHostnameGetResponseSSLSettingsEarlyHints(w.earlyHints)
	}
}

// fakeCustomHostnamePending makes a custom hostname what Cloudflare reports
// of a new one whose owner has not proven control of it yet: pending, not
// pointing at the zone, its certificate waiting for the records of its
// validation method.
func fakeCustomHostnamePending(object *custom_hostnames.CustomHostnameGetResponse) {
	object.Status = custom_hostnames.CustomHostnameGetResponseStatusPending
	object.VerificationErrors = []string{"custom hostname does not CNAME to this zone."}
	fakeCustomHostnameValidating(object)
}

// fakeCustomHostnameValidating makes a custom hostname's certificate wait for
// the records of its validation method.
func fakeCustomHostnameValidating(object *custom_hostnames.CustomHostnameGetResponse) {
	object.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusPendingValidation
	record := custom_hostnames.CustomHostnameGetResponseSSLValidationRecord{Status: "pending"}
	if object.SSL.Method == custom_hostnames.DCVMethodHTTP {
		record.HTTPURL = "http://" + object.Hostname + "/.well-known/acme-challenge/" + object.ID
		record.HTTPBody = "dcv-" + object.ID
	} else {
		record.TXTName, record.TXTValue = "_acme-challenge."+object.Hostname, "dcv-"+object.ID
	}
	object.SSL.ValidationRecords = []custom_hostnames.CustomHostnameGetResponseSSLValidationRecord{record}
}

// pendingCustomHostnameAPI is the fake as Cloudflare answers for a hostname
// whose owner has not created its records: a new custom hostname is pending,
// and a new certificate waits for its validation again. It records each
// list's params.
type pendingCustomHostnameAPI struct {
	fakeCustomHostnameAPI
	lists *[]custom_hostnames.CustomHostnameListParams
}

func (p pendingCustomHostnameAPI) New(ctx context.Context, params custom_hostnames.CustomHostnameNewParams,
	opts ...option.RequestOption) (*custom_hostnames.CustomHostnameNewResponse, error) {
	res, err := p.fakeCustomHostnameAPI.New(ctx, params, opts...)
	if err != nil {
		return nil, err
	}
	stored := p.objects[res.ID]
	fakeCustomHostnamePending(&stored)
	p.objects[res.ID] = stored
	res.Status = custom_hostnames.CustomHostnameNewResponseStatus(stored.Status)
	res.VerificationErrors = stored.VerificationErrors
	res.SSL.Status = custom_hostnames.CustomHostnameNewResponseSSLStatus(stored.SSL.Status)
	res.SSL.ValidationRecords = convertEach(stored.SSL.ValidationRecords,
		func(v custom_hostnames.CustomHostnameGetResponseSSLValidationRecord) custom_hostnames.CustomHostnameNewResponseSSLValidationRecord {
			return custom_hostnames.CustomHostnameNewResponseSSLValidationRecord{
				TXTName: v.TXTName, TXTValue: v.TXTValue, HTTPURL: v.HTTPURL, HTTPBody: v.HTTPBody, Status: v.Status,
			}
		})
	return res, nil
}

func (p pendingCustomHostnameAPI) Edit(ctx context.Context, id string, params custom_hostnames.CustomHostnameEditParams,
	opts ...option.RequestOption) (*custom_hostnames.CustomHostnameEditResponse, error) {
	res, err := p.fakeCustomHostnameAPI.Edit(ctx, id, params, opts...)
	if err != nil || !params.SSL.Present {
		return res, err
	}
	stored := p.objects[id]
	fakeCustomHostnameValidating(&stored)
	p.objects[id] = stored
	return res, nil
}

// editsCustomHostnameAPI is the fake, recording each Edit's params.
type editsCustomHostnameAPI struct {
	fakeCustomHostnameAPI
	edits *[]custom_hostnames.CustomHostnameEditParams
}

func (e editsCustomHostnameAPI) Edit(ctx context.Context, id string, params custom_hostnames.CustomHostnameEditParams,
	opts ...option.RequestOption) (*custom_hostnames.CustomHostnameEditResponse, error) {
	*e.edits = append(*e.edits, params)
	return e.fakeCustomHostnameAPI.Edit(ctx, id, params, opts...)
}

func (p pendingCustomHostnameAPI) List(ctx context.Context, params custom_hostnames.CustomHostnameListParams,
	opts ...option.RequestOption) (*pagination.V4PagePaginationArray[custom_hostnames.CustomHostnameListResponse], error) {
	*p.lists = append(*p.lists, params)
	return p.fakeCustomHostnameAPI.List(ctx, params, opts...)
}

var _ = Describe("CustomHostname hooks", func() {
	const (
		ns          = "default"
		accountName = "hostname-hooks-account"
		secretName  = "hostname-hooks-token"
		zoneName    = "hostname-hooks-zone"
		zoneID      = "hostname-hooks-zone-id"
		hostname    = "app.customer.example"
	)
	ctx := context.Background()
	key := types.NamespacedName{Name: "app", Namespace: ns}
	var (
		store   *fakeCRUDStore[custom_hostnames.CustomHostnameGetResponse]
		lists   []custom_hostnames.CustomHostnameListParams
		edits   []custom_hostnames.CustomHostnameEditParams
		pending bool
		r       *CustomHostnameReconciler
	)

	create := func(obj client.Object) {
		Expect(k8sClient.Create(ctx, obj)).To(Succeed())
		DeferCleanup(forceDelete, ctx, obj.DeepCopyObject().(client.Object), client.ObjectKeyFromObject(obj))
	}
	setReady := func(obj conditionedObject) {
		obj.SetConditions([]metav1.Condition{{Type: cloudflarev1alpha1.ConditionReady, Status: metav1.ConditionTrue,
			Reason: "Synced", LastTransitionTime: metav1.Now()}})
		Expect(k8sClient.Status().Update(ctx, obj)).To(Succeed())
	}
	createHostname := func(change func(*cloudflarev1alpha1.CustomHostname)) {
		obj := &cloudflarev1alpha1.CustomHostname{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace,
				Finalizers: []string{reconciler.Finalizer}},
			Spec: cloudflarev1alpha1.CustomHostnameSpec{
				ZoneRef: corev1.LocalObjectReference{Name: zoneName}, Hostname: hostname,
			},
		}
		if change != nil {
			change(obj)
		}
		create(obj)
	}
	get := func() *cloudflarev1alpha1.CustomHostname {
		obj := &cloudflarev1alpha1.CustomHostname{}
		Expect(k8sClient.Get(ctx, key, obj)).To(Succeed())
		return obj
	}
	ready := func() metav1.Condition {
		cond := meta.FindStatusCondition(get().Status.Conditions, cloudflarev1alpha1.ConditionReady)
		Expect(cond).NotTo(BeNil(), "no Ready condition")
		return *cond
	}
	reconcileOnce := func() (ctrl.Result, error) {
		return r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
	}
	// expectReason reconciles once and expects Ready's reason, and the
	// result to check the hostname again later, or at the next drift check.
	expectReason := func(reason string) {
		result, err := reconcileOnce()
		ExpectWithOffset(1, err).NotTo(HaveOccurred())
		ExpectWithOffset(1, ready().Reason).To(Equal(reason), ready().Message)
		if reason != "Synced" {
			ExpectWithOffset(1, result.RequeueAfter).To(Equal(customHostnameCheckInterval))
		}
	}
	id := func() string { return get().Status.CloudflareMetadata.CustomHostnameID }
	stored := func() custom_hostnames.CustomHostnameGetResponse { return store.objects[id()] }
	// change changes Cloudflare's copy of the custom hostname.
	change := func(edit func(*custom_hostnames.CustomHostnameGetResponse)) {
		object := stored()
		edit(&object)
		store.objects[object.ID] = object
	}
	update := func(edit func(*cloudflarev1alpha1.CustomHostname)) {
		obj := get()
		edit(obj)
		Expect(k8sClient.Update(ctx, obj)).To(Succeed())
	}
	sentSSL := func() custom_hostnames.CustomHostnameNewParamsSSL {
		return store.sent[len(store.sent)-1].(custom_hostnames.CustomHostnameNewParams).SSL.Value
	}

	BeforeEach(func() {
		store = newFakeCRUDStore[custom_hostnames.CustomHostnameGetResponse](customHostnameListPageSize, "")
		lists, edits, pending = nil, nil, true
		r = &CustomHostnameReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
			NewCustomHostnameAPI: func(string) (CustomHostnameAPI, error) {
				if !pending {
					return editsCustomHostnameAPI{fakeCustomHostnameAPI{store}, &edits}, nil
				}
				return pendingCustomHostnameAPI{fakeCustomHostnameAPI{store}, &lists}, nil
			}}
		create(&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: ns},
			Data:       map[string][]byte{"CF_API_TOKEN": []byte("token")},
		})
		account := &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountName},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID:      "account-id",
				TokenSecretRef: cloudflarev1alpha1.SecretReference{Name: secretName, Namespace: ns, Key: "CF_API_TOKEN"},
			},
		}
		create(account)
		setReady(account)
		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{Name: zoneName, Namespace: ns},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef:     corev1.LocalObjectReference{Name: accountName},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{Name: "saas.example"},
			},
		}
		create(zone)
		zone.Status.CloudflareMetadata.ZoneID = zoneID
		setReady(zone)
	})

	Describe("what it creates", func() {
		It("asks for a domain-validated certificate by TXT record, which the CRD defaults, and nothing else", func() {
			createHostname(nil)
			Expect(get().Spec.SSL.Method).To(Equal("txt"), "the CRD's default")
			expectReason(reasonPendingValidation)
			ssl := sentSSL()
			Expect(ssl.Method.Value).To(Equal(custom_hostnames.DCVMethodTXT))
			Expect(ssl.Type.Value).To(Equal(custom_hostnames.DomainValidationTypeDv))
			Expect(ssl.BundleMethod.Present).To(BeFalse())
			Expect(ssl.CertificateAuthority.Present).To(BeFalse())
			Expect(ssl.Settings.Present).To(BeFalse())
			Expect(store.writes).To(Equal(1))
		})

		It("sends the certificate's settings the spec sets", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.SSL = cloudflarev1alpha1.CustomHostnameSSL{
					Method: "http", BundleMethod: "optimal", CertificateAuthority: "lets_encrypt",
					Settings: &cloudflarev1alpha1.CustomHostnameSSLSettings{
						MinTLSVersion: "1.2", HTTP2: "off", TLS13: "on", EarlyHints: "on",
					},
				}
			})
			expectReason(reasonPendingValidation)
			ssl := sentSSL()
			Expect(ssl.Method.Value).To(Equal(custom_hostnames.DCVMethodHTTP))
			Expect(ssl.BundleMethod.Value).To(Equal(custom_hostnames.BundleMethodOptimal))
			Expect(ssl.CertificateAuthority.Value).To(Equal(shared.CertificateCALetsEncrypt))
			Expect(ssl.Method.Present && ssl.BundleMethod.Present && ssl.CertificateAuthority.Present &&
				ssl.Settings.Present).To(BeTrue())
			settings := ssl.Settings.Value
			Expect(settings.MinTLSVersion.Present && settings.HTTP2.Present && settings.TLS1_3.Present &&
				settings.EarlyHints.Present).To(BeTrue())
			Expect(string(settings.MinTLSVersion.Value)).To(Equal("1.2"))
			Expect(string(settings.HTTP2.Value)).To(Equal("off"))
			Expect(string(settings.TLS1_3.Value)).To(Equal("on"))
			Expect(string(settings.EarlyHints.Value)).To(Equal("on"))
			Expect(store.writes).To(Equal(1), "the new custom hostname holds what the spec asks for")
		})

		It("sends only the settings the spec sets", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.SSL.Settings = &cloudflarev1alpha1.CustomHostnameSSLSettings{HTTP2: "off"}
			})
			expectReason(reasonPendingValidation)
			settings := sentSSL().Settings.Value
			Expect(settings.HTTP2.Present).To(BeTrue())
			Expect(settings.MinTLSVersion.Present || settings.TLS1_3.Present || settings.EarlyHints.Present).To(BeFalse())
		})

		It("defaults the validation method of a manifest without ssl", func() {
			raw := &unstructured.Unstructured{Object: map[string]any{
				"apiVersion": cloudflarev1alpha1.GroupVersion.String(), "kind": "CustomHostname",
				"metadata": map[string]any{"name": key.Name, "namespace": key.Namespace},
				"spec":     map[string]any{"zoneRef": map[string]any{"name": zoneName}, "hostname": hostname},
			}}
			create(raw)
			Expect(get().Spec.SSL.Method).To(Equal("txt"))
		})

		It("refuses a hostname in capitals, which adoption could never find", func() {
			obj := &cloudflarev1alpha1.CustomHostname{
				ObjectMeta: metav1.ObjectMeta{Name: "capitals", Namespace: ns},
				Spec: cloudflarev1alpha1.CustomHostnameSpec{
					ZoneRef: corev1.LocalObjectReference{Name: zoneName}, Hostname: "App.Customer.Example",
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())
		})

		It("takes a wildcard hostname", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) { obj.Spec.Hostname = "*.customer.example" })
			expectReason(reasonPendingValidation)
		})

		It("refuses a validation method other than txt and http", func() {
			obj := &cloudflarev1alpha1.CustomHostname{
				ObjectMeta: metav1.ObjectMeta{Name: "email", Namespace: ns},
				Spec: cloudflarev1alpha1.CustomHostnameSpec{
					ZoneRef: corev1.LocalObjectReference{Name: zoneName}, Hostname: hostname,
					CustomHostnameSpecExtras: cloudflarev1alpha1.CustomHostnameSpecExtras{
						SSL: cloudflarev1alpha1.CustomHostnameSSL{Method: "email"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, obj)).NotTo(Succeed())
		})
	})

	Describe("activation", func() {
		It("waits for the records, reporting them, then is ready once the hostname and certificate are active", func() {
			createHostname(nil)
			expectReason(reasonPendingValidation)
			message := ready().Message
			Expect(message).To(Equal(`custom hostname "app.customer.example": hostname pending, certificate ` +
				"pending_validation. The hostname activates once its DNS points to the SaaS zone (a CNAME to the SaaS " +
				`zone's target), or, before that, once the TXT record _cf-custom-hostname.app.customer.example holds ` +
				`"ownership-` + id() + `". The certificate is validated with the TXT record ` +
				`_acme-challenge.app.customer.example with "dcv-` + id() + `". Cloudflare reports: custom hostname ` +
				"does not CNAME to this zone. (status.cloudflareMetadata holds the records and errors)"))
			metadata := get().Status.CloudflareMetadata
			Expect(metadata.HostnameStatus).To(Equal("pending"))
			Expect(metadata.SSLStatus).To(Equal("pending_validation"))
			Expect(metadata.OwnershipVerification).To(Equal(&cloudflarev1alpha1.CustomHostnameDNSRecord{
				Type: "txt", Name: "_cf-custom-hostname.app.customer.example", Value: "ownership-" + id(),
			}))
			Expect(metadata.OwnershipVerificationHTTP).To(Equal(&cloudflarev1alpha1.CustomHostnameHTTPToken{
				URL:  "http://app.customer.example/.well-known/cf-custom-hostname-challenge/" + id(),
				Body: "ownership-" + id(),
			}))
			Expect(metadata.SSLValidationRecords).To(Equal([]cloudflarev1alpha1.CustomHostnameValidationRecord{{
				TXTName: "_acme-challenge.app.customer.example", TXTValue: "dcv-" + id(), Status: "pending",
			}}))
			Expect(metadata.VerificationErrors).To(Equal([]string{"custom hostname does not CNAME to this zone."}))
			Expect(store.writes).To(Equal(1))

			By("checking again while nothing changed, writing nothing")
			expectReason(reasonPendingValidation)
			Expect(ready().Message).To(Equal(message), "the message stays the same from one check to the next")
			Expect(store.writes).To(Equal(1))

			By("the hostname activating first, its certificate still validating")
			change(func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status, o.VerificationErrors = custom_hostnames.CustomHostnameGetResponseStatusActive, nil
			})
			expectReason(reasonPendingValidation)
			Expect(ready().Message).To(Equal(`custom hostname "app.customer.example": hostname active, certificate ` +
				"pending_validation. The certificate is validated with the TXT record " +
				`_acme-challenge.app.customer.example with "dcv-` + id() + `" (status.cloudflareMetadata holds the ` +
				"records and errors)"))
			Expect(get().Status.CloudflareMetadata.VerificationErrors).To(BeEmpty())

			By("the certificate becoming active")
			change(fakeCustomHostnameActive)
			expectReason("Synced")
			metadata = get().Status.CloudflareMetadata
			Expect(metadata.HostnameStatus).To(Equal("active"))
			Expect(metadata.SSLStatus).To(Equal("active"))
			Expect(metadata.SSLValidationRecords).To(BeEmpty())
			Expect(store.writes).To(Equal(1))
		})

		It("reports the token to serve with the http method", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) { obj.Spec.SSL.Method = "http" })
			expectReason(reasonPendingValidation)
			Expect(ready().Message).To(ContainSubstring(`. The certificate is validated with "dcv-` + id() +
				`" served at http://app.customer.example/.well-known/acme-challenge/` + id() + ". Cloudflare"))
			Expect(get().Status.CloudflareMetadata.SSLValidationRecords).To(Equal(
				[]cloudflarev1alpha1.CustomHostnameValidationRecord{{
					HTTPURL:  "http://app.customer.example/.well-known/acme-challenge/" + id(),
					HTTPBody: "dcv-" + id(), Status: "pending",
				}}))
		})

		It("reports the statuses alone when Cloudflare gives no records yet", func() {
			createHostname(nil)
			expectReason(reasonPendingValidation)
			change(func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status, o.SSL.Status = "", custom_hostnames.CustomHostnameGetResponseSSLStatusInitializing
				o.OwnershipVerification = custom_hostnames.CustomHostnameGetResponseOwnershipVerification{}
				o.OwnershipVerificationHTTP = custom_hostnames.CustomHostnameGetResponseOwnershipVerificationHTTP{}
				o.SSL.ValidationRecords, o.VerificationErrors = nil, nil
			})
			expectReason(reasonPendingValidation)
			Expect(ready().Message).To(Equal(`custom hostname "app.customer.example": hostname unknown, certificate ` +
				"initializing. The hostname activates once its DNS points to the SaaS zone (a CNAME to the SaaS " +
				"zone's target) (status.cloudflareMetadata holds the records and errors)"))
			metadata := get().Status.CloudflareMetadata
			Expect(metadata.OwnershipVerification).To(BeNil())
			Expect(metadata.OwnershipVerificationHTTP).To(BeNil())
		})

		It("stays ready while the hostname redeploys", func() {
			pending = false
			createHostname(nil)
			expectReason("Synced")
			change(func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusActiveRedeploying
			})
			expectReason("Synced")
		})

		It("waits again while a renewal waits for new records", func() {
			pending = false
			createHostname(nil)
			expectReason("Synced")
			change(fakeCustomHostnameValidating)
			expectReason(reasonPendingValidation)
			Expect(ready().Message).To(ContainSubstring(`The certificate is validated with the TXT record ` +
				`_acme-challenge.app.customer.example with "dcv-` + id() + `"`))
			Expect(ready().Message).NotTo(ContainSubstring("_cf-custom-hostname"))
			Expect(ready().Message).NotTo(ContainSubstring("The hostname activates"))
		})

		Context("a hostname proxied on another Cloudflare zone", func() {
			// What Cloudflare reported on 2026-12-03 for a hostname still
			// proxied on another zone of Cloudflare's.
			const onOtherZone = "The hostname is using Cloudflare and cannot be activated with an TXT or HTTP " +
				"validation token. To activate the custom hostname, the DNS target needs to point to the SaaS zone"

			It("says that only its DNS pointing to the SaaS zone activates it, its certificate active", func() {
				createHostname(nil)
				expectReason(reasonPendingValidation)
				change(func(o *custom_hostnames.CustomHostnameGetResponse) {
					o.VerificationErrors = []string{onOtherZone}
					o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusActive
					o.SSL.ValidationRecords = nil
				})
				expectReason(reasonPendingValidation)
				message := ready().Message
				Expect(message).To(Equal(`custom hostname "app.customer.example": hostname pending, certificate ` +
					"active. The hostname is proxied on another Cloudflare zone, so it activates only once its DNS " +
					"points to the SaaS zone (a CNAME to the SaaS zone's target): the ownership TXT record and HTTP " +
					"token cannot activate it. Cloudflare reports: " + onOtherZone +
					" (status.cloudflareMetadata holds the records and errors)"))
				metadata := get().Status.CloudflareMetadata
				Expect(metadata.HostnameStatus).To(Equal("pending"))
				Expect(metadata.SSLStatus).To(Equal("active"))
				Expect(metadata.VerificationErrors).To(Equal([]string{onOtherZone}))
				Expect(metadata.OwnershipVerification).NotTo(BeNil(), "status still holds what Cloudflare reports")

				By("checking again while nothing changed, writing nothing")
				expectReason(reasonPendingValidation)
				Expect(ready().Message).To(Equal(message))
				Expect(store.writes).To(Equal(1), "kflare asks for no new validation by itself")

				By("the hostname's DNS pointing to the SaaS zone")
				change(fakeCustomHostnameActive)
				expectReason("Synced")
			})

			It("still names the records its certificate waits for", func() {
				createHostname(nil)
				expectReason(reasonPendingValidation)
				change(func(o *custom_hostnames.CustomHostnameGetResponse) {
					o.VerificationErrors = []string{"custom hostname does not CNAME to this zone.", onOtherZone}
				})
				expectReason(reasonPendingValidation)
				message := ready().Message
				Expect(message).To(ContainSubstring("hostname pending, certificate pending_validation. The hostname " +
					"is proxied on another Cloudflare zone"))
				Expect(message).To(ContainSubstring(`. The certificate is validated with the TXT record ` +
					`_acme-challenge.app.customer.example with "dcv-` + id() + `". Cloudflare reports: custom ` +
					"hostname does not CNAME to this zone.; " + onOtherZone + " ("))
				Expect(message).NotTo(ContainSubstring("_cf-custom-hostname"))
			})

			DescribeTable("tells it by either part of Cloudflare's error, in any case",
				func(verificationError string, want bool) {
					Expect(customHostnameOnOtherZone(&custom_hostnames.CustomHostnameGetResponse{
						VerificationErrors: []string{"custom hostname does not CNAME to this zone.", verificationError},
					})).To(Equal(want))
				},
				Entry("the whole error", onOtherZone, true),
				Entry("its first sentence", "The hostname is using Cloudflare and cannot be activated", true),
				Entry("its second sentence", "the DNS target needs to point to the SaaS zone", true),
				Entry("in capitals", "THE HOSTNAME IS USING CLOUDFLARE", true),
				Entry("another error", "custom hostname does not point to the zone", false),
			)
		})

		DescribeTable("reports ValidationFailed once Cloudflare gives up",
			func(edit func(*custom_hostnames.CustomHostnameGetResponse), want string) {
				createHostname(nil)
				expectReason(reasonPendingValidation)
				change(edit)
				expectReason(reasonValidationFailed)
				Expect(ready().Message).To(ContainSubstring(want))
				Expect(ready().Message).To(ContainSubstring("change spec.ssl, or delete and recreate the resource"))
				Expect(store.writes).To(Equal(1), "kflare requests no new certificate by itself")
			},
			Entry("a blocked hostname", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusBlocked
				o.VerificationErrors = []string{"hostname is blocked"}
			}, `custom hostname "app.customer.example": hostname blocked, certificate pending_validation. `+
				"Cloudflare reports: hostname is blocked. Fix what Cloudflare reports"),
			Entry("a hostname pending and blocked", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusPendingBlocked
			}, "hostname pending_blocked,"),
			Entry("a moved hostname", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusMoved
			}, "hostname moved,"),
			Entry("a blocked test", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusTestBlocked
			}, "hostname test_blocked,"),
			Entry("a failed test", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.Status = custom_hostnames.CustomHostnameGetResponseStatusTestFailed
			}, "hostname test_failed,"),
			Entry("a validation that timed out", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusValidationTimedOut
				o.VerificationErrors = nil
				o.SSL.ValidationErrors = []custom_hostnames.CustomHostnameGetResponseSSLValidationError{
					{Message: "TXT record not found"}, {Message: "CAA record forbids the CA"},
				}
			}, "certificate validation_timed_out. Cloudflare reports: TXT record not found; CAA record forbids the "+
				"CA. Fix"),
			Entry("an initialization that timed out", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusInitializingTimedOut
			}, "certificate initializing_timed_out."),
			Entry("an issuance that timed out", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusIssuanceTimedOut
			}, "certificate issuance_timed_out."),
			Entry("a deployment that timed out", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusDeploymentTimedOut
			}, "certificate deployment_timed_out."),
			Entry("an expired certificate", func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Status = custom_hostnames.CustomHostnameGetResponseSSLStatusExpired
			}, "certificate expired."),
		)

		It("reports the error statuses carry", func() {
			createHostname(nil)
			expectReason(reasonPendingValidation)
			change(func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.ValidationErrors = []custom_hostnames.CustomHostnameGetResponseSSLValidationError{
					{Message: "TXT record not found"},
				}
			})
			expectReason(reasonPendingValidation)
			Expect(get().Status.CloudflareMetadata.SSLValidationErrors).To(Equal([]string{"TXT record not found"}))
			Expect(ready().Message).To(ContainSubstring(". Cloudflare reports: custom hostname does not CNAME to this " +
				"zone.; TXT record not found ("))
		})
	})

	Describe("the certificate's drift", func() {
		BeforeEach(func() { pending = false })

		// expectCorrected changes Cloudflare's certificate of a synced
		// custom hostname, and expects the next reconcile to send the ssl
		// object back, alone, and then to leave it.
		expectCorrected := func(setup func(*cloudflarev1alpha1.CustomHostname),
			drift func(*custom_hostnames.CustomHostnameGetResponse)) {
			createHostname(setup)
			expectReason("Synced")
			change(drift)
			writes, before := store.writes, corrections("CustomHostname")
			expectReason("Synced")
			ExpectWithOffset(1, store.writes).To(Equal(writes+1), "the certificate is written back")
			ExpectWithOffset(1, corrections("CustomHostname")).To(Equal(before+1), "a drift correction")
			expectReason("Synced")
			ExpectWithOffset(1, store.writes).To(Equal(writes+1), "and then left alone")
		}

		It("corrects the validation method", func() {
			expectCorrected(nil, func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.Method = custom_hostnames.DCVMethodHTTP
			})
			Expect(stored().SSL.Method).To(Equal(custom_hostnames.DCVMethodTXT))
		})

		It("corrects the bundle method the spec sets", func() {
			expectCorrected(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.SSL.BundleMethod = "force"
			}, func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.BundleMethod = custom_hostnames.BundleMethodOptimal
			})
			Expect(stored().SSL.BundleMethod).To(Equal(custom_hostnames.BundleMethodForce))
		})

		It("corrects the certificate authority the spec sets", func() {
			expectCorrected(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.SSL.CertificateAuthority = "ssl_com"
			}, func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.CertificateAuthority = shared.CertificateCAGoogle
			})
			Expect(stored().SSL.CertificateAuthority).To(Equal(shared.CertificateCASSLCom))
		})

		DescribeTable("corrects each setting the spec sets",
			func(settings cloudflarev1alpha1.CustomHostnameSSLSettings,
				drift func(*custom_hostnames.CustomHostnameGetResponseSSLSettings)) {
				expectCorrected(func(obj *cloudflarev1alpha1.CustomHostname) {
					obj.Spec.SSL.Settings = &settings
				}, func(o *custom_hostnames.CustomHostnameGetResponse) { drift(&o.SSL.Settings) })
				Expect(customHostnameSSLDifferences(get(), new(stored()))).To(BeEmpty())
			},
			Entry("minTLSVersion", cloudflarev1alpha1.CustomHostnameSSLSettings{MinTLSVersion: "1.3"},
				func(s *custom_hostnames.CustomHostnameGetResponseSSLSettings) { s.MinTLSVersion = "1.0" }),
			Entry("http2", cloudflarev1alpha1.CustomHostnameSSLSettings{HTTP2: "off"},
				func(s *custom_hostnames.CustomHostnameGetResponseSSLSettings) { s.HTTP2 = "on" }),
			Entry("tls13", cloudflarev1alpha1.CustomHostnameSSLSettings{TLS13: "off"},
				func(s *custom_hostnames.CustomHostnameGetResponseSSLSettings) { s.TLS1_3 = "on" }),
			Entry("earlyHints", cloudflarev1alpha1.CustomHostnameSSLSettings{EarlyHints: "on"},
				func(s *custom_hostnames.CustomHostnameGetResponseSSLSettings) { s.EarlyHints = "off" }),
		)

		It("leaves what the spec does not set at Cloudflare's values", func() {
			createHostname(nil)
			expectReason("Synced")
			change(func(o *custom_hostnames.CustomHostnameGetResponse) {
				o.SSL.BundleMethod, o.SSL.CertificateAuthority = custom_hostnames.BundleMethodForce,
					shared.CertificateCASSLCom
				o.SSL.Settings = custom_hostnames.CustomHostnameGetResponseSSLSettings{
					MinTLSVersion: "1.3", HTTP2: "off", TLS1_3: "off", EarlyHints: "on",
				}
			})
			writes := store.writes
			expectReason("Synced")
			Expect(store.writes).To(Equal(writes))
		})

		It("sends a change of spec.ssl alone, and waits for the new certificate's validation", func() {
			pending = true
			createHostname(nil)
			expectReason(reasonPendingValidation)
			change(fakeCustomHostnameActive)
			expectReason("Synced")
			writes := store.writes
			update(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.SSL.Settings = &cloudflarev1alpha1.CustomHostnameSSLSettings{MinTLSVersion: "1.2"}
			})
			expectReason(reasonPendingValidation)
			Expect(store.writes).To(Equal(writes + 1))
			Expect(string(stored().SSL.Settings.MinTLSVersion)).To(Equal("1.2"))
			Expect(get().Status.CloudflareMetadata.SSLStatus).To(Equal("pending_validation"),
				"status records the certificate as Cloudflare reports it after the change")
		})

		It("changes the origin without sending the ssl object", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer = "origin.saas.example"
			})
			expectReason("Synced")
			writes := store.writes
			update(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer = "origin2.saas.example"
			})
			expectReason("Synced")
			Expect(store.writes).To(Equal(writes + 1))
			Expect(stored().CustomOriginServer).To(Equal("origin2.saas.example"))
		})

		It("changes the origin and the certificate in two writes", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer = "origin.saas.example"
			})
			expectReason("Synced")
			writes := store.writes
			update(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer, obj.Spec.SSL.Method = "origin2.saas.example", "http"
			})
			expectReason("Synced")
			Expect(store.writes).To(Equal(writes + 2))
			Expect(stored().CustomOriginServer).To(Equal("origin2.saas.example"))
			Expect(stored().SSL.Method).To(Equal(custom_hostnames.DCVMethodHTTP))
		})

		It("reports a refused change of the certificate", func() {
			createHostname(nil)
			expectReason("Synced")
			change(func(o *custom_hostnames.CustomHostnameGetResponse) { o.SSL.Method = custom_hostnames.DCVMethodHTTP })
			store.updateErr = v7APIError(http.MethodPatch, "zones/"+zoneID+"/custom_hostnames/"+id(),
				http.StatusBadRequest, 1414, "invalid ssl")
			_, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(ready().Reason).To(Equal("TerminalError"))
			Expect(ready().Message).To(ContainSubstring("invalid ssl"))
		})

		It("reports a failed read after the change, and retries", func() {
			createHostname(nil)
			expectReason("Synced")
			change(func(o *custom_hostnames.CustomHostnameGetResponse) { o.SSL.Method = custom_hostnames.DCVMethodHTTP })
			store.arrive = func(call string) {
				if call == "update" {
					store.getErr = v7APIError(http.MethodGet, "zones/"+zoneID+"/custom_hostnames/"+id(),
						http.StatusInternalServerError, 1000, "internal error")
				}
			}
			_, err := reconcileOnce()
			Expect(err).To(HaveOccurred())
			Expect(ready().Reason).To(Equal("APIError"))
			Expect(stored().SSL.Method).To(Equal(custom_hostnames.DCVMethodTXT), "the change was written")
		})

		It("names the certificate's fields it differs in when observed, records the statuses, and writes nothing",
			func() {
				createHostname(nil)
				expectReason("Synced")
				setManagementPolicy(ctx, get(), reconciler.ManagementPolicyObserve)
				change(func(o *custom_hostnames.CustomHostnameGetResponse) {
					o.SSL.Method = custom_hostnames.DCVMethodHTTP
					fakeCustomHostnameValidating(o)
				})
				writes := store.writes
				_, err := reconcileOnce()
				Expect(err).NotTo(HaveOccurred())
				Expect(ready().Reason).To(Equal(reasonDriftDetected))
				Expect(ready().Message).To(ContainSubstring("differs from the spec in: ssl.method."))
				Expect(get().Status.CloudflareMetadata.SSLStatus).To(Equal("pending_validation"))
				Expect(store.writes).To(Equal(writes))
			})
	})

	Describe("the custom origin's server name", func() {
		BeforeEach(func() { pending = false })

		withSNI := func(sni string) func(*cloudflarev1alpha1.CustomHostname) {
			return func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer, obj.Spec.CustomOriginSNI = "origin.saas.example", sni
			}
		}

		DescribeTable("takes the values Cloudflare takes",
			func(hostname, sni string) {
				createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
					obj.Spec.Hostname = hostname
					withSNI(sni)(obj)
				})
			},
			Entry("the request's Host header", hostname, ":request_host_header:"),
			Entry("the hostname", hostname, hostname),
			Entry("a subdomain of the hostname", hostname, "origin."+hostname),
			Entry("the custom origin's name", hostname, "origin.saas.example"),
			Entry("another subdomain of the zone", hostname, "sni.saas.example"),
		)

		DescribeTable("refuses the values Cloudflare refuses",
			func(hostname string, edit func(*cloudflarev1alpha1.CustomHostname), message string) {
				obj := &cloudflarev1alpha1.CustomHostname{
					ObjectMeta: metav1.ObjectMeta{Name: "sni", Namespace: ns},
					Spec: cloudflarev1alpha1.CustomHostnameSpec{
						ZoneRef: corev1.LocalObjectReference{Name: zoneName}, Hostname: hostname,
					},
				}
				edit(obj)
				err := k8sClient.Create(ctx, obj)
				Expect(err).To(HaveOccurred())
				Expect(err.Error()).To(ContainSubstring(message))
			},
			Entry("a wildcard hostname", "*.customer.example", withSNI(":request_host_header:"),
				"customOriginSNI is not supported for a wildcard hostname"),
			Entry("the fallback origin", hostname, func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginSNI = ":request_host_header:"
			}, "customOriginSNI needs customOriginServer"),
		)

		It("sends it on create, changes it in place, and corrects it", func() {
			createHostname(withSNI(":request_host_header:"))
			expectReason("Synced")
			params := store.sent[len(store.sent)-1].(custom_hostnames.CustomHostnameNewParams)
			Expect(params.CustomOriginSNI.Value).To(Equal(":request_host_header:"))
			Expect(params.CustomOriginSNI.Present).To(BeTrue())
			Expect(store.writes).To(Equal(1))

			update(func(obj *cloudflarev1alpha1.CustomHostname) { obj.Spec.CustomOriginSNI = hostname })
			expectReason("Synced")
			Expect(store.writes).To(Equal(2))
			Expect(stored().CustomOriginSNI).To(Equal(hostname))

			change(func(o *custom_hostnames.CustomHostnameGetResponse) { o.CustomOriginSNI = ":request_host_header:" })
			expectReason("Synced")
			Expect(store.writes).To(Equal(3))
			Expect(stored().CustomOriginSNI).To(Equal(hostname))
			expectReason("Synced")
			Expect(store.writes).To(Equal(3))
		})

		It("sends it again with a change of the origin", func() {
			createHostname(withSNI("origin.saas.example"))
			expectReason("Synced")
			update(func(obj *cloudflarev1alpha1.CustomHostname) { obj.Spec.CustomOriginServer = "origin2.saas.example" })
			expectReason("Synced")
			Expect(edits).To(HaveLen(1))
			Expect(edits[0].CustomOriginServer.Value).To(Equal("origin2.saas.example"))
			Expect(edits[0].CustomOriginSNI.Present).To(BeTrue())
			Expect(edits[0].CustomOriginSNI.Value).To(Equal("origin.saas.example"))
			Expect(edits[0].SSL.Present).To(BeFalse())
			Expect(stored().CustomOriginServer).To(Equal("origin2.saas.example"))
			Expect(stored().CustomOriginSNI).To(Equal("origin.saas.example"))
		})

		It("reports a name Cloudflare refuses", func() {
			store.createErr = v7APIError(http.MethodPost, "zones/"+zoneID+"/custom_hostnames", http.StatusBadRequest,
				1400, "custom_origin_sni is invalid")
			createHostname(withSNI("sni.elsewhere.example"))
			_, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(ready().Reason).To(Equal("TerminalError"))
			Expect(ready().Message).To(ContainSubstring("custom_origin_sni is invalid"))
		})

		It("leaves Cloudflare's alone when unset, and sends none", func() {
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Spec.CustomOriginServer = "origin.saas.example"
			})
			expectReason("Synced")
			Expect(store.sent[len(store.sent)-1].(custom_hostnames.CustomHostnameNewParams).CustomOriginSNI.Present).
				To(BeFalse())
			change(func(o *custom_hostnames.CustomHostnameGetResponse) { o.CustomOriginSNI = ":request_host_header:" })
			expectReason("Synced")
			Expect(store.writes).To(Equal(1))

			update(func(obj *cloudflarev1alpha1.CustomHostname) { obj.Spec.CustomOriginServer = "origin2.saas.example" })
			expectReason("Synced")
			Expect(edits).To(HaveLen(1))
			Expect(edits[0].CustomOriginServer.Value).To(Equal("origin2.saas.example"))
			Expect(edits[0].CustomOriginSNI.Present).To(BeFalse())
		})

		It("names it when observed, and writes nothing", func() {
			createHostname(withSNI(":request_host_header:"))
			expectReason("Synced")
			setManagementPolicy(ctx, get(), reconciler.ManagementPolicyObserve)
			change(func(o *custom_hostnames.CustomHostnameGetResponse) { o.CustomOriginSNI = hostname })
			writes := store.writes
			_, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(ready().Reason).To(Equal(reasonDriftDetected))
			Expect(ready().Message).To(ContainSubstring("differs from the spec in: customOriginSNI."))
			Expect(store.writes).To(Equal(writes))
		})
	})

	Describe("finding its custom hostname", func() {
		It("asks Cloudflare for its hostname alone, and adopts it", func() {
			pending = true
			seeded := custom_hostnames.CustomHostnameGetResponse{ID: "theirs", Hostname: hostname}
			fakeCustomHostnameSeed(&seeded)
			store.objects["theirs"] = seeded
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Annotations = map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt}
			})
			expectReason("Synced")
			Expect(id()).To(Equal("theirs"))
			Expect(lists).NotTo(BeEmpty())
			Expect(lists[0].Hostname.Value.Exact.Value).To(Equal(hostname))
			Expect(lists[0].Hostname.Value.Exact.Present).To(BeTrue())
		})

		It("checks the hostnames Cloudflare lists, in every page, in case its filter does not apply", func() {
			pending = true
			store.pageCap = 5
			for _, other := range []string{"a", "b", "c", "d", "e", "f"} {
				object := custom_hostnames.CustomHostnameGetResponse{ID: "other-" + other,
					Hostname: other + ".customer.example"}
				fakeCustomHostnameSeed(&object)
				store.objects[object.ID] = object
			}
			object := custom_hostnames.CustomHostnameGetResponse{ID: "theirs", Hostname: hostname}
			fakeCustomHostnameSeed(&object)
			store.objects[object.ID] = object
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Annotations = map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt}
			})
			expectReason("Synced")
			Expect(id()).To(Equal("theirs"))
			Expect(store.listPages).To(Equal([]int64{1, 2}))
		})

		It("finds none for a hostname that only shares a prefix", func() {
			pending = true
			object := custom_hostnames.CustomHostnameGetResponse{ID: "theirs", Hostname: "app.customer.example.org"}
			fakeCustomHostnameSeed(&object)
			store.objects[object.ID] = object
			createHostname(func(obj *cloudflarev1alpha1.CustomHostname) {
				obj.Annotations = map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt}
			})
			_, err := reconcileOnce()
			Expect(err).NotTo(HaveOccurred())
			Expect(ready().Reason).To(Equal(reasonNotFound))
		})

		It("reports a failed list", func() {
			store.listErr = v7APIError(http.MethodGet, "zones/"+zoneID+"/custom_hostnames",
				http.StatusInternalServerError, 1000, "internal error")
			createHostname(nil)
			_, err := reconcileOnce()
			Expect(err).To(HaveOccurred())
			Expect(ready().Reason).To(Equal("APIError"))
			Expect(store.writes).To(BeZero())
		})
	})
})
