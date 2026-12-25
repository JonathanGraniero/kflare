/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
)

// Worker script formats.
const (
	// WorkerFormatModule is an ES module exporting handlers (export default { fetch() {} }).
	WorkerFormatModule = "module"
	// WorkerFormatServiceWorker is the older addEventListener("fetch", ...) syntax.
	WorkerFormatServiceWorker = "serviceWorker"
)

// WorkerScriptSpecExtras holds what a WorkerScript's spec asks for: a Worker's
// upload is a multipart request, so its fields and calls stay hand-written.
// +kubebuilder:validation:XValidation:rule="has(self.script) != has(self.scriptConfigMapRef)",message="exactly one of script or scriptConfigMapRef must be set"
type WorkerScriptSpecExtras struct {
	// Name is the Worker's script name in Cloudflare. Immutable after creation.
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([a-z0-9_-]{0,61}[a-z0-9])?$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name string `json:"name"`

	// Script is the Worker source code. Set either this or ScriptConfigMapRef.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Script *string `json:"script,omitempty"`

	// ScriptConfigMapRef reads the Worker source code from a key of a
	// ConfigMap in the same namespace. Set either this or Script.
	// +optional
	ScriptConfigMapRef *WorkerKeyReference `json:"scriptConfigMapRef,omitempty"`

	// Format is the script syntax: "module" (ES modules) or "serviceWorker".
	// +kubebuilder:validation:Enum=module;serviceWorker
	// +kubebuilder:default=module
	// +optional
	Format string `json:"format,omitempty"`

	// CompatibilityDate pins the Workers runtime behaviour (YYYY-MM-DD).
	// +kubebuilder:validation:Pattern=`^\d{4}-\d{2}-\d{2}$`
	// +optional
	CompatibilityDate string `json:"compatibilityDate,omitempty"`

	// CompatibilityFlags enable or disable individual runtime features.
	// +kubebuilder:validation:MaxItems=64
	// +optional
	CompatibilityFlags []string `json:"compatibilityFlags,omitempty"`

	// Bindings expose values and resources to the Worker as environment
	// bindings. Names must be unique.
	// +listType=map
	// +listMapKey=name
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Bindings []WorkerBinding `json:"bindings,omitempty"`
}

// WorkerKeyReference selects a key of a ConfigMap or Secret in the same
// namespace as the WorkerScript. Both must exist; there is no optional form.
type WorkerKeyReference struct {
	// Name of the ConfigMap or Secret.
	// +kubebuilder:validation:MinLength=1
	Name string `json:"name"`

	// Key within the ConfigMap or Secret.
	// +kubebuilder:validation:MinLength=1
	Key string `json:"key"`
}

// WorkerBinding exposes one value or resource to the Worker under Name.
// Exactly one source must be set. plainText, kvNamespaceID and r2BucketName
// are deprecated names of text, namespaceID and bucketName (#194).
// +kubebuilder:validation:XValidation:rule="[has(self.text) || has(self.plainText), has(self.secretKeyRef), has(self.kvNamespaceRef), has(self.namespaceID) || has(self.kvNamespaceID), has(self.r2BucketRef), has(self.bucketName) || has(self.r2BucketName)].filter(x, x).size() == 1",message="exactly one of text, secretKeyRef, kvNamespaceRef, namespaceID, r2BucketRef or bucketName must be set"
// +kubebuilder:validation:XValidation:rule="!(has(self.text) && has(self.plainText))",message="set text only: plainText is its deprecated name"
// +kubebuilder:validation:XValidation:rule="!(has(self.namespaceID) && has(self.kvNamespaceID))",message="set namespaceID only: kvNamespaceID is its deprecated name"
// +kubebuilder:validation:XValidation:rule="!(has(self.bucketName) && has(self.r2BucketName))",message="set bucketName only: r2BucketName is its deprecated name"
// +kubebuilder:validation:XValidation:rule="!has(self.type) || (self.type == 'plain_text' ? has(self.text) || has(self.plainText) : self.type == 'secret_text' ? has(self.secretKeyRef) : self.type == 'kv_namespace' ? has(self.kvNamespaceRef) || has(self.namespaceID) || has(self.kvNamespaceID) : has(self.r2BucketRef) || has(self.bucketName) || has(self.r2BucketName))",message="type must match the source: plain_text for text, secret_text for secretKeyRef, kv_namespace for kvNamespaceRef or namespaceID, r2_bucket for r2BucketRef or bucketName"
type WorkerBinding struct {
	// Name of the binding, as seen by the Worker (env.NAME).
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// Type is the binding's type, as Cloudflare names it. Optional: kflare
	// infers it from the source, and refuses a type that does not match it.
	// +kubebuilder:validation:Enum=plain_text;secret_text;kv_namespace;r2_bucket
	// +optional
	Type string `json:"type,omitempty"`

	// Text binds a plain text value.
	// +kubebuilder:validation:MinLength=1
	// +optional
	Text *string `json:"text,omitempty"`

	// PlainText is the deprecated name of text.
	// +kubebuilder:validation:MinLength=1
	// +optional
	PlainText *string `json:"plainText,omitempty"`

	// SecretKeyRef binds a secret text value read from a key of a Secret in
	// the same namespace. The value is sent to Cloudflare and never written
	// to this resource's status.
	// +optional
	SecretKeyRef *WorkerKeyReference `json:"secretKeyRef,omitempty"`

	// KVNamespaceRef binds the Workers KV namespace of a KVNamespace in the
	// same namespace. The Worker is uploaded once the KVNamespace is ready,
	// and the KVNamespace is not deleted while this binding exists.
	// +optional
	KVNamespaceRef *corev1.LocalObjectReference `json:"kvNamespaceRef,omitempty"`

	// NamespaceID binds a Workers KV namespace by ID. Prefer kvNamespaceRef
	// for namespaces managed by kflare.
	// +kubebuilder:validation:MinLength=1
	// +optional
	NamespaceID *string `json:"namespaceID,omitempty"`

	// KVNamespaceID is the deprecated name of namespaceID.
	// +kubebuilder:validation:MinLength=1
	// +optional
	KVNamespaceID *string `json:"kvNamespaceID,omitempty"`

	// R2BucketRef binds the R2 bucket of an R2Bucket in the same namespace.
	// The Worker is uploaded once the R2Bucket is ready, and the R2Bucket is
	// not deleted while this binding exists.
	// +optional
	R2BucketRef *corev1.LocalObjectReference `json:"r2BucketRef,omitempty"`

	// BucketName binds an R2 bucket by name. Prefer r2BucketRef for buckets
	// managed by kflare.
	// +kubebuilder:validation:MinLength=1
	// +optional
	BucketName *string `json:"bucketName,omitempty"`

	// R2BucketName is the deprecated name of bucketName.
	// +kubebuilder:validation:MinLength=1
	// +optional
	R2BucketName *string `json:"r2BucketName,omitempty"`
}

// WorkerScriptMetadataExtras holds metadata returned by the Cloudflare API.
type WorkerScriptMetadataExtras struct {
	// Etag is Cloudflare's hash of the uploaded code. It does not change when
	// only bindings or compatibility settings change.
	Etag string `json:"etag,omitempty"`

	// ModifiedOn is the modification time Cloudflare reported for kflare's
	// last upload, kept at full precision. A different value on Cloudflare
	// means the Worker was changed outside kflare.
	ModifiedOn string `json:"modifiedOn,omitempty"`
}

// WorkerScriptStatusExtras holds what kflare records about its last upload.
type WorkerScriptStatusExtras struct {
	// AppliedHash identifies the desired state last uploaded: the script,
	// format, compatibility settings and bindings. Secret bindings contribute
	// the Secret's UID and resourceVersion, never its value.
	AppliedHash string `json:"appliedHash,omitempty"`
}
