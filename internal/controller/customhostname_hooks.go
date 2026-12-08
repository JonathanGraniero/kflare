/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/custom_hostnames"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
)

const (
	// customHostnameCheckInterval is how soon a CustomHostname whose
	// hostname or certificate is not active reads it again. Activation waits
	// for its owner's DNS records and Cloudflare's own checks, which take
	// minutes; reading each pending hostname more often would spend its
	// token's budget on a zone that onboards many at once.
	customHostnameCheckInterval = 5 * time.Minute

	// reasonPendingValidation is Ready's reason while Cloudflare waits for
	// the records that prove control of the hostname, or for its certificate.
	reasonPendingValidation = "PendingValidation"
	// reasonValidationFailed is Ready's reason once Cloudflare has given up:
	// the hostname is blocked or moved, or its certificate's validation,
	// issuance or deployment timed out, or the certificate expired.
	reasonValidationFailed = "ValidationFailed"

	// customHostnameSSLType is the only certificate type Cloudflare issues
	// for a custom hostname: domain validated.
	customHostnameSSLType = custom_hostnames.DomainValidationTypeDv
)

// customHostnameHooks are what a CustomHostname does beyond the shared loop: it
// finds its custom hostname with Cloudflare's hostname filter rather than
// paging through the zone's, it sends and compares the custom origin's server
// name, which the extras hold, and the ssl object on its own, and it is ready
// only once Cloudflare has activated the hostname and its certificate,
// recording what its owner must do until then.
var customHostnameHooks = crudHooks[*cloudflarev1alpha1.CustomHostname, CustomHostnameAPI,
	custom_hostnames.CustomHostnameGetResponse]{
	find:              findCustomHostname,
	matches:           customHostnameMatches,
	differences:       customHostnameDifferences,
	synced:            syncCustomHostname,
	syncedDifferences: customHostnameSyncedDifferences,
}

// findCustomHostname returns the ID of the zone's custom hostname with the
// resource's hostname, or "". It asks Cloudflare for that hostname alone
// (hostname.exact), as a SaaS zone may hold thousands, and checks each it is
// given, in case the filter is not applied.
func findCustomHostname(ctx context.Context, _ client.Client, api CustomHostnameAPI,
	obj *cloudflarev1alpha1.CustomHostname, zoneID string, _ map[string]string) (string,
	*custom_hostnames.CustomHostnameGetResponse, error) {
	listed, err := findInPages(func(page int64) (
		*pagination.V4PagePaginationArray[custom_hostnames.CustomHostnameListResponse], error) {
		var params custom_hostnames.CustomHostnameListParams
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		params.Hostname.Value.Exact.Value, params.Hostname.Value.Exact.Present = obj.Spec.Hostname, true
		params.Hostname.Present = true
		params.Page.Value, params.Page.Present = float64(page), true
		params.PerPage.Value, params.PerPage.Present = customHostnameListPageSize, true
		return api.List(ctx, params)
	}, func(listed *custom_hostnames.CustomHostnameListResponse) bool {
		return listed.Hostname == obj.Spec.Hostname
	})
	if err != nil || listed == nil {
		return "", nil, err
	}
	return listed.ID, nil, nil
}

// customHostnameDifferences names the origin's fields a custom hostname does
// not hold as the spec asks: each only when the spec sets it, as Cloudflare
// keeps its own otherwise. The ssl object is compared on its own
// (customHostnameSSLDifferences), as syncCustomHostname changes it.
func customHostnameDifferences(obj *cloudflarev1alpha1.CustomHostname,
	current *custom_hostnames.CustomHostnameGetResponse, _ map[string]string) []string {
	var fields []string
	if obj.Spec.CustomOriginServer != "" && current.CustomOriginServer != obj.Spec.CustomOriginServer {
		fields = append(fields, "customOriginServer")
	}
	if obj.Spec.CustomOriginSNI != "" && current.CustomOriginSNI != obj.Spec.CustomOriginSNI {
		fields = append(fields, "customOriginSNI")
	}
	return fields
}

// customHostnameMatches compares a custom hostname's origin with the spec
// (customHostnameDifferences).
func customHostnameMatches(obj *cloudflarev1alpha1.CustomHostname,
	current *custom_hostnames.CustomHostnameGetResponse, refs map[string]string) bool {
	return len(customHostnameDifferences(obj, current, refs)) == 0
}

// customHostnameNewBody adds the custom origin's server name and the ssl
// object to a new custom hostname's params.
func customHostnameNewBody(obj *cloudflarev1alpha1.CustomHostname, _ map[string]string,
	params *custom_hostnames.CustomHostnameNewParams) {
	if obj.Spec.CustomOriginSNI != "" {
		params.CustomOriginSNI.Value, params.CustomOriginSNI.Present = obj.Spec.CustomOriginSNI, true
	}
	ssl := obj.Spec.SSL
	var body custom_hostnames.CustomHostnameNewParamsSSL
	body.Method.Value, body.Method.Present = custom_hostnames.DCVMethod(ssl.Method), true
	body.Type.Value, body.Type.Present = customHostnameSSLType, true
	if ssl.BundleMethod != "" {
		body.BundleMethod.Value, body.BundleMethod.Present = custom_hostnames.BundleMethod(ssl.BundleMethod), true
	}
	if ssl.CertificateAuthority != "" {
		body.CertificateAuthority.Value, body.CertificateAuthority.Present =
			shared.CertificateCA(ssl.CertificateAuthority), true
	}
	if s := ssl.Settings; s != nil {
		var settings custom_hostnames.CustomHostnameNewParamsSSLSettings
		setIf(&settings.MinTLSVersion.Value, &settings.MinTLSVersion.Present,
			custom_hostnames.CustomHostnameNewParamsSSLSettingsMinTLSVersion(s.MinTLSVersion))
		setIf(&settings.HTTP2.Value, &settings.HTTP2.Present,
			custom_hostnames.CustomHostnameNewParamsSSLSettingsHTTP2(s.HTTP2))
		setIf(&settings.TLS1_3.Value, &settings.TLS1_3.Present,
			custom_hostnames.CustomHostnameNewParamsSSLSettingsTLS1_3(s.TLS13))
		setIf(&settings.EarlyHints.Value, &settings.EarlyHints.Present,
			custom_hostnames.CustomHostnameNewParamsSSLSettingsEarlyHints(s.EarlyHints))
		body.Settings.Value, body.Settings.Present = settings, true
	}
	params.SSL.Value, params.SSL.Present = body, true
}

// customHostnameEditBody adds the custom origin's server name to a change of
// the origin, when the spec sets it. It leaves the ssl object out: Cloudflare
// takes an ssl object it is sent as a request to validate the certificate
// again (Cloudflare's docs), so syncCustomHostname sends it alone, and only
// when it differs.
func customHostnameEditBody(obj *cloudflarev1alpha1.CustomHostname, _ map[string]string,
	params *custom_hostnames.CustomHostnameEditParams) {
	if obj.Spec.CustomOriginSNI != "" {
		params.CustomOriginSNI.Value, params.CustomOriginSNI.Present = obj.Spec.CustomOriginSNI, true
	}
}

// customHostnameEditSSL is the ssl object a change of the certificate sends:
// all of the spec's, as a new custom hostname's.
func customHostnameEditSSL(obj *cloudflarev1alpha1.CustomHostname) custom_hostnames.CustomHostnameEditParamsSSL {
	ssl := obj.Spec.SSL
	var body custom_hostnames.CustomHostnameEditParamsSSL
	body.Method.Value, body.Method.Present = custom_hostnames.DCVMethod(ssl.Method), true
	body.Type.Value, body.Type.Present = customHostnameSSLType, true
	if ssl.BundleMethod != "" {
		body.BundleMethod.Value, body.BundleMethod.Present = custom_hostnames.BundleMethod(ssl.BundleMethod), true
	}
	if ssl.CertificateAuthority != "" {
		body.CertificateAuthority.Value, body.CertificateAuthority.Present =
			shared.CertificateCA(ssl.CertificateAuthority), true
	}
	if s := ssl.Settings; s != nil {
		var settings custom_hostnames.CustomHostnameEditParamsSSLSettings
		setIf(&settings.MinTLSVersion.Value, &settings.MinTLSVersion.Present,
			custom_hostnames.CustomHostnameEditParamsSSLSettingsMinTLSVersion(s.MinTLSVersion))
		setIf(&settings.HTTP2.Value, &settings.HTTP2.Present,
			custom_hostnames.CustomHostnameEditParamsSSLSettingsHTTP2(s.HTTP2))
		setIf(&settings.TLS1_3.Value, &settings.TLS1_3.Present,
			custom_hostnames.CustomHostnameEditParamsSSLSettingsTLS1_3(s.TLS13))
		setIf(&settings.EarlyHints.Value, &settings.EarlyHints.Present,
			custom_hostnames.CustomHostnameEditParamsSSLSettingsEarlyHints(s.EarlyHints))
		body.Settings.Value, body.Settings.Present = settings, true
	}
	return body
}

// setIf sets a param's value, and marks it present, when value is set.
func setIf[T ~string](field *T, present *bool, value T) {
	if value != "" {
		*field, *present = value, true
	}
}

// customHostnameSSLDifferences names the fields of spec.ssl whose value the
// custom hostname's certificate does not hold. The method is always compared,
// as the CRD defaults it; a field left unset keeps Cloudflare's value, as
// Cloudflare fills in its own bundle method, certificate authority and
// settings.
func customHostnameSSLDifferences(obj *cloudflarev1alpha1.CustomHostname,
	current *custom_hostnames.CustomHostnameGetResponse) []string {
	ssl, stored := obj.Spec.SSL, current.SSL
	settings := ssl.Settings
	if settings == nil {
		settings = &cloudflarev1alpha1.CustomHostnameSSLSettings{}
	}
	var fields []string
	for _, field := range []struct {
		name        string
		want, holds string
	}{
		{"ssl.method", ssl.Method, string(stored.Method)},
		{"ssl.bundleMethod", ssl.BundleMethod, string(stored.BundleMethod)},
		{"ssl.certificateAuthority", ssl.CertificateAuthority, string(stored.CertificateAuthority)},
		{"ssl.settings.minTLSVersion", settings.MinTLSVersion, string(stored.Settings.MinTLSVersion)},
		{"ssl.settings.http2", settings.HTTP2, string(stored.Settings.HTTP2)},
		{"ssl.settings.tls13", settings.TLS13, string(stored.Settings.TLS1_3)},
		{"ssl.settings.earlyHints", settings.EarlyHints, string(stored.Settings.EarlyHints)},
	} {
		if field.want != "" && field.want != field.holds {
			fields = append(fields, field.name)
		}
	}
	return fields
}

// customHostnameSyncedDifferences names the fields of spec.ssl an observed
// custom hostname differs in, and records its activation in status, as
// syncCustomHostname does for one kflare manages.
func customHostnameSyncedDifferences(_ context.Context, _ CustomHostnameAPI, obj *cloudflarev1alpha1.CustomHostname,
	_ string, current *custom_hostnames.CustomHostnameGetResponse) ([]string, error) {
	recordCustomHostname(obj, current)
	return customHostnameSSLDifferences(obj, current), nil
}

// syncCustomHostname finishes the sync of a custom hostname whose origin is the
// spec's. It changes the certificate when spec.ssl differs from it, records
// the hostname's activation and certificate in status, and reports the
// resource ready only once both are active. Until then it reports
// PendingValidation, with the records the hostname's owner must create, or
// ValidationFailed once Cloudflare has given up, and reads the hostname again
// after customHostnameCheckInterval: Cloudflare activates it on its own once
// the records are in place.
func syncCustomHostname(ctx context.Context, c client.Client, api CustomHostnameAPI,
	obj *cloudflarev1alpha1.CustomHostname, zoneID string,
	current *custom_hostnames.CustomHostnameGetResponse) (ctrl.Result, bool, error) {
	if len(customHostnameSSLDifferences(obj, current)) > 0 {
		var params custom_hostnames.CustomHostnameEditParams
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		params.SSL.Value, params.SSL.Present = customHostnameEditSSL(obj), true
		if _, err := api.Edit(ctx, current.ID, params); err != nil {
			result, err := handleCloudflareError(ctx, c, obj, err)
			return result, true, err
		}
		recordDriftCorrection("CustomHostname", obj)
		log.FromContext(ctx).Info("Updated the custom hostname's certificate", "id", current.ID)
		// The certificate's status and validation records change with it:
		// read them as Cloudflare now reports them.
		var get custom_hostnames.CustomHostnameGetParams
		get.ZoneID.Value, get.ZoneID.Present = zoneID, true
		updated, err := api.Get(ctx, current.ID, get)
		if err != nil {
			result, err := handleCloudflareError(ctx, c, obj, err)
			return result, true, err
		}
		current = updated
	}

	recordCustomHostname(obj, current)
	what := fmt.Sprintf("custom hostname %q", obj.Spec.Hostname)
	switch {
	case customHostnameActive(current):
		return ctrl.Result{}, false, nil
	case customHostnameFailed(current):
		return ctrl.Result{RequeueAfter: customHostnameCheckInterval}, true,
			updateNotReady(ctx, c, obj, reasonValidationFailed, customHostnameFailure(what, current))
	default:
		return ctrl.Result{RequeueAfter: customHostnameCheckInterval}, true,
			updateNotReady(ctx, c, obj, reasonPendingValidation, customHostnamePending(what, current))
	}
}

// customHostnameActive reports whether Cloudflare serves the hostname with its
// certificate. A hostname that is active again after a change
// (active_redeploying) still serves.
func customHostnameActive(current *custom_hostnames.CustomHostnameGetResponse) bool {
	return (current.Status == custom_hostnames.CustomHostnameGetResponseStatusActive ||
		current.Status == custom_hostnames.CustomHostnameGetResponseStatusActiveRedeploying) &&
		current.SSL.Status == custom_hostnames.CustomHostnameGetResponseSSLStatusActive
}

// failedHostnameStatuses are the hostname statuses Cloudflare does not move on
// from without a person: blocked (Cloudflare's review), moved (the hostname no
// longer points at the zone, for 7 days) and the failed tests.
var failedHostnameStatuses = []custom_hostnames.CustomHostnameGetResponseStatus{
	custom_hostnames.CustomHostnameGetResponseStatusBlocked,
	custom_hostnames.CustomHostnameGetResponseStatusPendingBlocked,
	custom_hostnames.CustomHostnameGetResponseStatusMoved,
	custom_hostnames.CustomHostnameGetResponseStatusTestBlocked,
	custom_hostnames.CustomHostnameGetResponseStatusTestFailed,
}

// failedSSLStatuses are the certificate statuses Cloudflare does not move on
// from without a person: a step that timed out, which a new request for the
// certificate restarts, and an expired certificate.
var failedSSLStatuses = []custom_hostnames.CustomHostnameGetResponseSSLStatus{
	custom_hostnames.CustomHostnameGetResponseSSLStatusInitializingTimedOut,
	custom_hostnames.CustomHostnameGetResponseSSLStatusValidationTimedOut,
	custom_hostnames.CustomHostnameGetResponseSSLStatusIssuanceTimedOut,
	custom_hostnames.CustomHostnameGetResponseSSLStatusDeploymentTimedOut,
	custom_hostnames.CustomHostnameGetResponseSSLStatusExpired,
}

// customHostnameFailed reports whether Cloudflare has given up activating the
// hostname or issuing its certificate.
func customHostnameFailed(current *custom_hostnames.CustomHostnameGetResponse) bool {
	return slices.Contains(failedHostnameStatuses, current.Status) ||
		slices.Contains(failedSSLStatuses, current.SSL.Status)
}

// onOtherZoneErrors are the words of the verification error Cloudflare reports
// for a hostname that is proxied on another Cloudflare zone (seen live on
// 2026-12-03: "The hostname is using Cloudflare and cannot be activated with
// an TXT or HTTP validation token. To activate the custom hostname, the DNS
// target needs to point to the SaaS zone"). Cloudflare gives it no code.
var onOtherZoneErrors = []string{"is using cloudflare", "point to the saas zone"}

// customHostnameOnOtherZone reports whether Cloudflare says the hostname is
// proxied on another Cloudflare zone, which no ownership record or token can
// activate: only its DNS pointing to the SaaS zone does.
func customHostnameOnOtherZone(current *custom_hostnames.CustomHostnameGetResponse) bool {
	for _, e := range current.VerificationErrors {
		for _, words := range onOtherZoneErrors {
			if strings.Contains(strings.ToLower(e), words) {
				return true
			}
		}
	}
	return false
}

// customHostnameStatuses opens the messages of a custom hostname that is not
// ready: the hostname's status and its certificate's, both named, so that a
// certificate already active next to a pending hostname shows.
func customHostnameStatuses(what string, current *custom_hostnames.CustomHostnameGetResponse) string {
	return fmt.Sprintf("%s: hostname %s, certificate %s", what, orUnknown(string(current.Status)),
		orUnknown(string(current.SSL.Status)))
}

// customHostnamePending is the message of a custom hostname that waits for its
// owner: the statuses, what activates the hostname (its DNS pointing to the
// SaaS zone, or the ownership record, unless Cloudflare reports that the
// hostname is proxied on another Cloudflare zone, where only the DNS does),
// each record or token the certificate waits for, with the values
// status.cloudflareMetadata records, and the errors Cloudflare reports.
func customHostnamePending(what string, current *custom_hostnames.CustomHostnameGetResponse) string {
	var b strings.Builder
	b.WriteString(customHostnameStatuses(what, current))
	switch {
	case current.Status == custom_hostnames.CustomHostnameGetResponseStatusActive ||
		current.Status == custom_hostnames.CustomHostnameGetResponseStatusActiveRedeploying:
	case customHostnameOnOtherZone(current):
		b.WriteString(". The hostname is proxied on another Cloudflare zone, so it activates only once its DNS " +
			"points to the SaaS zone (a CNAME to the SaaS zone's target): the ownership TXT record and HTTP token " +
			"cannot activate it")
	default:
		b.WriteString(". The hostname activates once its DNS points to the SaaS zone (a CNAME to the SaaS zone's " +
			"target)")
		if v := current.OwnershipVerification; v.Name != "" {
			fmt.Fprintf(&b, ", or, before that, once the TXT record %s holds %q", v.Name, v.Value)
		}
	}
	var records []string
	for _, r := range current.SSL.ValidationRecords {
		switch {
		case r.TXTName != "":
			records = append(records, fmt.Sprintf("the TXT record %s with %q", r.TXTName, r.TXTValue))
		case r.HTTPURL != "":
			records = append(records, fmt.Sprintf("%q served at %s", r.HTTPBody, r.HTTPURL))
		}
	}
	if len(records) > 0 {
		fmt.Fprintf(&b, ". The certificate is validated with %s", strings.Join(records, ", and "))
	}
	b.WriteString(customHostnameErrors(current))
	return b.String() + " (status.cloudflareMetadata holds the records and errors)"
}

// customHostnameErrors is the sentence that gives the errors Cloudflare
// reports of the hostname's verification and the certificate's validation,
// or "" when it reports none.
func customHostnameErrors(current *custom_hostnames.CustomHostnameGetResponse) string {
	errs := slices.Clone(current.VerificationErrors)
	for _, e := range current.SSL.ValidationErrors {
		errs = append(errs, e.Message)
	}
	if len(errs) == 0 {
		return ""
	}
	return ". Cloudflare reports: " + strings.Join(errs, "; ")
}

// customHostnameFailure is the message of a custom hostname Cloudflare has
// given up on: the statuses, and the errors it reports. kflare asks for no
// new validation by itself: a person does, through the spec.
func customHostnameFailure(what string, current *custom_hostnames.CustomHostnameGetResponse) string {
	return customHostnameStatuses(what, current) + customHostnameErrors(current) + ". Fix what Cloudflare " +
		"reports, then change spec.ssl, or delete and recreate the resource, to request the certificate again"
}

// orUnknown returns status, or "unknown" when Cloudflare reported none.
func orUnknown(status string) string {
	if status == "" {
		return "unknown"
	}
	return status
}

// recordCustomHostname records in status what Cloudflare reports of the
// hostname's activation and certificate.
func recordCustomHostname(obj *cloudflarev1alpha1.CustomHostname, current *custom_hostnames.CustomHostnameGetResponse) {
	metadata := &obj.Status.CloudflareMetadata
	metadata.HostnameStatus = string(current.Status)
	metadata.SSLStatus = string(current.SSL.Status)
	metadata.OwnershipVerification = nil
	if v := current.OwnershipVerification; v.Name != "" {
		metadata.OwnershipVerification = &cloudflarev1alpha1.CustomHostnameDNSRecord{
			Type: string(v.Type), Name: v.Name, Value: v.Value,
		}
	}
	metadata.OwnershipVerificationHTTP = nil
	if v := current.OwnershipVerificationHTTP; v.HTTPURL != "" {
		metadata.OwnershipVerificationHTTP = &cloudflarev1alpha1.CustomHostnameHTTPToken{
			URL: v.HTTPURL, Body: v.HTTPBody,
		}
	}
	metadata.SSLValidationRecords = nil
	for _, r := range current.SSL.ValidationRecords {
		metadata.SSLValidationRecords = append(metadata.SSLValidationRecords,
			cloudflarev1alpha1.CustomHostnameValidationRecord{
				TXTName: r.TXTName, TXTValue: r.TXTValue, HTTPURL: r.HTTPURL, HTTPBody: r.HTTPBody, Status: r.Status,
			})
	}
	metadata.VerificationErrors = slices.Clone(current.VerificationErrors)
	metadata.SSLValidationErrors = nil
	for _, e := range current.SSL.ValidationErrors {
		metadata.SSLValidationErrors = append(metadata.SSLValidationErrors, e.Message)
	}
}
