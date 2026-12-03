/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package v1alpha1

// CustomHostnameSNIHostHeader is the value of customOriginSNI that sends the
// request's Host header as the server name.
const CustomHostnameSNIHostHeader = ":request_host_header:"

// CustomHostnameSpecExtras holds what a CustomHostname's spec asks for that
// an entry cannot say: the custom origin's server name, whose values depend on
// the hostname, and what cloudflare-go v7 nests in the custom hostname's ssl
// object. The kind's hooks send and compare them, the ssl object on its own,
// so that a change of the origin never restarts the certificate's validation.
// +kubebuilder:validation:XValidation:rule="!has(self.customOriginSNI) || self.customOriginSNI == ':request_host_header:' || self.customOriginSNI == self.hostname || self.customOriginSNI.endsWith('.' + self.hostname)",message="customOriginSNI must be :request_host_header:, the hostname, or a subdomain of the hostname"
// +kubebuilder:validation:XValidation:rule="!has(self.customOriginSNI) || !self.hostname.startsWith('*.')",message="customOriginSNI is not supported for a wildcard hostname"
// +kubebuilder:validation:XValidation:rule="!has(self.customOriginSNI) || has(self.customOriginServer)",message="customOriginSNI needs customOriginServer: Cloudflare does not rewrite the server name sent to the fallback origin"
type CustomHostnameSpecExtras struct {
	// CustomOriginSNI rewrites the server name (SNI) Cloudflare sends to the
	// custom origin in the TLS handshake, which is otherwise the custom
	// origin's name: ":request_host_header:" sends the request's Host header,
	// and the hostname, or a subdomain of it, sends that name. It needs
	// customOriginServer, and is not supported for a wildcard hostname. SNI
	// rewrites need an entitlement Cloudflare's account team grants (its
	// docs; how Cloudflare refuses the field without it is not verified
	// live). An Origin Rule's SNI override
	// takes precedence over it. When unset, kflare leaves Cloudflare's value
	// alone.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=255
	// +optional
	CustomOriginSNI string `json:"customOriginSNI,omitempty"`

	// SSL configures the certificate Cloudflare issues for the hostname: a
	// domain-validated (dv) certificate, validated by the method given.
	// Changing a field sends the whole object again, alone, on which
	// Cloudflare validates the certificate again.
	// +kubebuilder:default={}
	// +optional
	SSL CustomHostnameSSL `json:"ssl"`
}

// CustomHostnameSSL is the certificate a custom hostname asks for.
type CustomHostnameSSL struct {
	// Method is how the certificate authority validates the hostname: txt,
	// by a TXT record at the name status.cloudflareMetadata.sslValidationRecords
	// gives, or http, by a token at a URL of the hostname, which Cloudflare
	// serves itself once the hostname points at the zone. Defaults to txt,
	// which works before the hostname points at the zone.
	// +kubebuilder:validation:Enum=txt;http
	// +kubebuilder:default=txt
	// +optional
	Method string `json:"method,omitempty"`

	// BundleMethod is the certificate chain Cloudflare serves: ubiquitous
	// (Cloudflare's default), optimal or force. When unset, kflare leaves
	// Cloudflare's alone.
	// +kubebuilder:validation:Enum=ubiquitous;optimal;force
	// +optional
	BundleMethod string `json:"bundleMethod,omitempty"`

	// CertificateAuthority is the certificate authority that issues the
	// certificate: google, lets_encrypt or ssl_com. When unset, Cloudflare
	// picks one, and kflare leaves its choice alone.
	// +kubebuilder:validation:Enum=google;lets_encrypt;ssl_com
	// +optional
	CertificateAuthority string `json:"certificateAuthority,omitempty"`

	// Settings are the TLS settings of connections to the hostname. A setting
	// left unset keeps Cloudflare's value.
	// +optional
	Settings *CustomHostnameSSLSettings `json:"settings,omitempty"`
}

// CustomHostnameSSLSettings are a custom hostname's TLS settings.
type CustomHostnameSSLSettings struct {
	// MinTLSVersion is the lowest TLS version the hostname accepts.
	// +kubebuilder:validation:Enum="1.0";"1.1";"1.2";"1.3"
	// +optional
	MinTLSVersion string `json:"minTLSVersion,omitempty"`

	// HTTP2 turns HTTP/2 on or off.
	// +kubebuilder:validation:Enum=on;off
	// +optional
	HTTP2 string `json:"http2,omitempty"`

	// TLS13 turns TLS 1.3 on or off.
	// +kubebuilder:validation:Enum=on;off
	// +optional
	TLS13 string `json:"tls13,omitempty"`

	// EarlyHints turns Early Hints on or off.
	// +kubebuilder:validation:Enum=on;off
	// +optional
	EarlyHints string `json:"earlyHints,omitempty"`
}

// CustomHostnameMetadataExtras holds what the hooks record of a custom
// hostname's activation and certificate: what the hostname's owner must put
// in their DNS, or serve, for Cloudflare to activate the hostname and issue
// its certificate.
type CustomHostnameMetadataExtras struct {
	// HostnameStatus is the hostname's activation status in Cloudflare, such
	// as pending, active or blocked.
	// +optional
	HostnameStatus string `json:"hostnameStatus,omitempty"`

	// SSLStatus is the status of the hostname's certificate, such as
	// initializing, pending_validation, pending_deployment or active.
	// +optional
	SSLStatus string `json:"sslStatus,omitempty"`

	// OwnershipVerification is the TXT record that proves the hostname is the
	// zone owner's to use, for a hostname that does not point at the zone yet.
	// +optional
	OwnershipVerification *CustomHostnameDNSRecord `json:"ownershipVerification,omitempty"`

	// OwnershipVerificationHTTP is the token Cloudflare looks for at a URL of
	// the hostname instead, once it points at the zone.
	// +optional
	OwnershipVerificationHTTP *CustomHostnameHTTPToken `json:"ownershipVerificationHTTP,omitempty"`

	// SSLValidationRecords are what the certificate authority checks before
	// it issues the certificate: a TXT record with the txt method, a token at
	// a URL with the http method.
	// +optional
	SSLValidationRecords []CustomHostnameValidationRecord `json:"sslValidationRecords,omitempty"`

	// VerificationErrors are Cloudflare's errors activating the hostname.
	// +optional
	VerificationErrors []string `json:"verificationErrors,omitempty"`

	// SSLValidationErrors are the certificate authority's errors validating
	// the hostname.
	// +optional
	SSLValidationErrors []string `json:"sslValidationErrors,omitempty"`
}

// CustomHostnameDNSRecord is a DNS record a custom hostname's owner creates.
type CustomHostnameDNSRecord struct {
	// Type is the record's type, txt.
	Type string `json:"type,omitempty"`
	// Name is the record's name.
	Name string `json:"name,omitempty"`
	// Value is the record's content.
	Value string `json:"value,omitempty"`
}

// CustomHostnameHTTPToken is a token served at a URL of the hostname.
type CustomHostnameHTTPToken struct {
	// URL is where the token is looked for.
	URL string `json:"url,omitempty"`
	// Body is the token.
	Body string `json:"body,omitempty"`
}

// CustomHostnameValidationRecord is one check of the certificate authority.
type CustomHostnameValidationRecord struct {
	// TXTName is the name of the TXT record the certificate authority checks.
	// +optional
	TXTName string `json:"txtName,omitempty"`
	// TXTValue is the content it expects.
	// +optional
	TXTValue string `json:"txtValue,omitempty"`
	// HTTPURL is the URL the certificate authority checks with the http
	// method.
	// +optional
	HTTPURL string `json:"httpURL,omitempty"`
	// HTTPBody is the content it expects there.
	// +optional
	HTTPBody string `json:"httpBody,omitempty"`
	// Status is the record's status, as Cloudflare reports it.
	// +optional
	Status string `json:"status,omitempty"`
}
