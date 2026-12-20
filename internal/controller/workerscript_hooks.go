/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package controller

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"mime/multipart"
	"net/textproto"
	"slices"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/packages/pagination"
	"github.com/cloudflare/cloudflare-go/v7/workers"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
)

//+kubebuilder:rbac:groups="",resources=configmaps,verbs=get;list;watch
//+kubebuilder:rbac:groups=kflare.dev,resources=kvnamespaces;r2buckets,verbs=get;list;watch

// The values a WorkerScript's resolve hook gives its calls, besides each
// binding's, under workerBindingValue.
const (
	workerScriptValue = "script"
	workerHashValue   = "hash"
	workerFormatValue = "format"
)

// workerBindingValue is the key of the value a binding of this name gives, and
// workerBindingJurisdiction that of an R2 bucket's jurisdiction, when it is not
// the default one.
func workerBindingValue(name string) string        { return "binding/" + name }
func workerBindingJurisdiction(name string) string { return "binding/" + name + "/jurisdiction" }

// workerScriptObject is a Worker, as Cloudflare lists it. An upload also
// carries what status records of it: hash, with uploaded set. workerScriptListed
// is the same: a Worker is listed, and read, through the account's list.
type workerScriptObject struct {
	ID         string
	Etag       string
	ModifiedOn time.Time
	uploaded   bool
	hash       string
}

type workerScriptListed = workerScriptObject

// WorkerScriptAPI is the part of cloudflare-go v7's workers.ScriptService a
// WorkerScript calls, and a Worker's upload; tests inject a fake.
type WorkerScriptAPI interface {
	Upload(ctx context.Context, accountID, scriptName string,
		upload workerScriptUpload) (*workers.ScriptUpdateResponse, error)
	List(ctx context.Context, params workers.ScriptListParams,
		opts ...option.RequestOption) (*pagination.SinglePage[workers.ScriptListResponse], error)
	Delete(ctx context.Context, scriptName string, params workers.ScriptDeleteParams,
		opts ...option.RequestOption) (*workers.ScriptDeleteResponse, error)
}

// The names of a Worker's script part: an ES module's, which the metadata's
// main_module names, or a service worker's, its body_part. cloudflare-go
// v0.119 sent these.
const (
	workerModulePart = "worker.mjs"
	workerScriptPart = "script"
)

// workerScriptUpload is a Worker's upload: its metadata, as v7 types it, and
// its script.
type workerScriptUpload struct {
	metadata workers.ScriptUpdateParamsMetadata
	script   string
	module   bool
}

// workerScriptService is cloudflare-go v7's script service with a Worker's
// upload. v7.16.0's Update sends the metadata as form fields
// (metadata.bindings.0.name, ...) where Cloudflare reads one part of JSON, so
// Upload sends the body v0.119 sent, through Update.
type workerScriptService struct {
	*workers.ScriptService
}

func (s *workerScriptService) Upload(ctx context.Context, accountID, scriptName string,
	upload workerScriptUpload) (*workers.ScriptUpdateResponse, error) {
	body, contentType, err := upload.multipart()
	if err != nil {
		return nil, err
	}
	var params workers.ScriptUpdateParams
	params.AccountID.Value, params.AccountID.Present = accountID, true
	return s.Update(ctx, scriptName, params, option.WithRequestBody(contentType, body))
}

// multipart encodes the upload: the metadata as JSON, then the script, under
// the name the metadata gives it.
func (u workerScriptUpload) multipart() (body []byte, contentType string, err error) {
	metadata, err := u.metadata.MarshalJSON()
	if err != nil {
		return nil, "", err
	}
	var buf bytes.Buffer
	writer := multipart.NewWriter(&buf)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="metadata"`)
	header.Set("Content-Type", "application/json")
	part, err := writer.CreatePart(header)
	if err != nil {
		return nil, "", err
	}
	if _, err := part.Write(metadata); err != nil {
		return nil, "", err
	}
	header = textproto.MIMEHeader{}
	if u.module {
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q; filename=%[1]q`, workerModulePart))
		header.Set("Content-Type", "application/javascript+module")
	} else {
		header.Set("Content-Disposition", fmt.Sprintf(`form-data; name=%q`, workerScriptPart))
		header.Set("Content-Type", "application/javascript")
	}
	if part, err = writer.CreatePart(header); err != nil {
		return nil, "", err
	}
	if _, err := part.Write([]byte(u.script)); err != nil {
		return nil, "", err
	}
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return buf.Bytes(), writer.FormDataContentType(), nil
}

// defaultWorkerScriptAPI is the production factory: cloudflare-go v7's
// workers.ScriptService, built from cfpkg.New's options for the token.
func defaultWorkerScriptAPI(token string) (WorkerScriptAPI, error) {
	client, err := cfpkg.New(token)
	if err != nil {
		return nil, err
	}
	return &workerScriptService{ScriptService: workers.NewScriptService(client.V7Options()...)}, nil
}

// workerScriptKind describes WorkerScripts to the shared CRUD reconciler. An
// upload creates a Worker and replaces one with the same name, so a Worker this
// resource has not uploaded yet is an existing one, which it replaces only as
// its adoption policy allows. It uploads the Worker when the desired state
// changed since the last upload, when the Worker is missing from Cloudflare, or
// when Cloudflare reports a modification time other than the one from kflare's
// last upload. Cloudflare's etag only covers the code, so it cannot reveal a
// binding or compatibility change made outside kflare; the modification time
// can.
var workerScriptKind = crudResourceKind[*cloudflarev1alpha1.WorkerScript, WorkerScriptAPI, workerScriptObject,
	workerScriptListed]{
	name:      "WorkerScript",
	noun:      "Worker",
	newObject: func() *cloudflarev1alpha1.WorkerScript { return &cloudflarev1alpha1.WorkerScript{} },
	newList:   func() client.ObjectList { return &cloudflarev1alpha1.WorkerScriptList{} },

	accountRef:     func(obj *cloudflarev1alpha1.WorkerScript) string { return obj.Spec.AccountRef.Name },
	key:            func(obj *cloudflarev1alpha1.WorkerScript) string { return obj.Spec.Name },
	claimLabel:     cloudflarev1alpha1.WorkerScriptIDLabel,
	conflictReason: reasonNameConflict,
	// The modification time records an upload: a WorkerScript of an earlier
	// release has no scriptName in status, and owns its Worker all the same.
	statusID: func(obj *cloudflarev1alpha1.WorkerScript) string {
		if obj.Status.CloudflareMetadata.ModifiedOn == "" {
			return ""
		}
		return obj.Spec.Name
	},
	observe: func(obj *cloudflarev1alpha1.WorkerScript, current *workerScriptObject) {
		if !current.uploaded {
			return
		}
		obj.Status.CloudflareMetadata.ScriptName = current.ID
		obj.Status.CloudflareMetadata.Etag = current.Etag
		obj.Status.CloudflareMetadata.ModifiedOn = formatModifiedOn(current.ModifiedOn)
		obj.Status.AppliedHash = current.hash
	},

	id: func(current *workerScriptObject) string { return current.ID },

	get: func(ctx context.Context, api WorkerScriptAPI, _ *cloudflarev1alpha1.WorkerScript, accountID,
		id string) (*workerScriptObject, error) {
		found, err := listedWorker(ctx, api, accountID, id)
		if err != nil || found != nil {
			return found, err
		}
		return &workerScriptObject{}, nil
	},
	create: func(ctx context.Context, api WorkerScriptAPI, accountID string, obj *cloudflarev1alpha1.WorkerScript,
		refs map[string]string) (*workerScriptObject, error) {
		return uploadWorker(ctx, api, accountID, obj, refs)
	},
	update: func(ctx context.Context, api WorkerScriptAPI, obj *cloudflarev1alpha1.WorkerScript, accountID, _ string,
		refs map[string]string) (*workerScriptObject, error) {
		return uploadWorker(ctx, api, accountID, obj, refs)
	},
	delete: func(ctx context.Context, api WorkerScriptAPI, obj *cloudflarev1alpha1.WorkerScript, accountID, _ string) error {
		var params workers.ScriptDeleteParams
		params.AccountID.Value, params.AccountID.Present = accountID, true
		_, err := api.Delete(ctx, obj.Spec.Name, params)
		return err
	},

	hooks: crudHooks[*cloudflarev1alpha1.WorkerScript, WorkerScriptAPI, workerScriptObject]{
		// What kflare uploaded last, not what the Worker holds: the hash of the
		// script and bindings it sent. So a Worker kflare did not upload cannot
		// be observed (no differences) until kflare reads a Worker's script and
		// bindings back, which needs its move onto cloudflare-go v7 (#134).
		matches: func(obj *cloudflarev1alpha1.WorkerScript, current *workerScriptObject, refs map[string]string) bool {
			return current.uploaded || refs[workerHashValue] == obj.Status.AppliedHash &&
				formatModifiedOn(current.ModifiedOn) == obj.Status.CloudflareMetadata.ModifiedOn
		},
		resolve: resolveWorkerUpload,
		gone:    func(current *workerScriptObject) bool { return current.ID == "" },
		sourceChanged: func(obj *cloudflarev1alpha1.WorkerScript, refs map[string]string) bool {
			return refs[workerHashValue] != obj.Status.AppliedHash
		},
		find: func(ctx context.Context, _ client.Client, api WorkerScriptAPI, obj *cloudflarev1alpha1.WorkerScript,
			accountID string, _ map[string]string) (string, *workerScriptObject, error) {
			found, err := listedWorker(ctx, api, accountID, obj.Spec.Name)
			if err != nil || found == nil {
				return "", nil, err
			}
			return found.ID, found, nil
		},
		watch: watchWorkerSources,
	},
}

// listedWorker returns the account's Worker named name, or nil when it has
// none: Cloudflare's read of a script returns only its code.
func listedWorker(ctx context.Context, api WorkerScriptAPI, accountID, name string) (*workerScriptObject, error) {
	var params workers.ScriptListParams
	params.AccountID.Value, params.AccountID.Present = accountID, true
	listed, err := api.List(ctx, params)
	if err != nil {
		return nil, err
	}
	for _, worker := range listed.Result {
		if worker.ID == name {
			// Status records the etag of kflare's own uploads only.
			return &workerScriptObject{ID: worker.ID, ModifiedOn: worker.ModifiedOn}, nil
		}
	}
	return nil, nil
}

// uploadWorker uploads the Worker refs describes.
func uploadWorker(ctx context.Context, api WorkerScriptAPI, accountID string, ws *cloudflarev1alpha1.WorkerScript,
	refs map[string]string) (*workerScriptObject, error) {
	resp, err := api.Upload(ctx, accountID, ws.Spec.Name, workerUpload(ws, refs))
	if err != nil {
		return nil, err
	}
	return &workerScriptObject{uploaded: true, hash: refs[workerHashValue],
		ID: ws.Spec.Name, Etag: resp.Etag, ModifiedOn: resp.ModifiedOn}, nil
}

// formatModifiedOn renders a modification time at full precision, so a
// stored value compares equal to the same instant reported later.
func formatModifiedOn(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// resolveWorkerUpload resolves the script source and binding values into refs,
// together with a hash identifying that desired state. A missing ConfigMap or
// Secret is reported and picked up again by the watches on both kinds.
//
// Secret values go into refs, which lives for this reconcile, but not into the
// hash: a Secret contributes its UID, resourceVersion and the key's name
// instead, so the hash (stored in status) reveals nothing about the value yet
// changes whenever it does.
func resolveWorkerUpload(ctx context.Context, c client.Client, ws *cloudflarev1alpha1.WorkerScript,
	refs map[string]string) *conditionError {
	script, srcErr := scriptSource(ctx, c, ws)
	if srcErr != nil {
		return srcErr
	}

	format := ws.Spec.Format
	if format == "" {
		format = cloudflarev1alpha1.WorkerFormatModule
	}
	refs[workerScriptValue], refs[workerFormatValue] = script, format

	// Each field is written %q-quoted on its own line, so the encoding is
	// unambiguous and writing to the hash cannot fail.
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "script=%q\nformat=%q\ncompatibilityDate=%q\ncompatibilityFlags=%q\n",
		script, format, ws.Spec.CompatibilityDate, ws.Spec.CompatibilityFlags)

	for _, b := range ws.Spec.Bindings {
		b = withAPINames(b)
		var kind, value, hashed string
		switch {
		case b.Text != nil:
			kind, value, hashed = "plainText", *b.Text, *b.Text
		case b.KVNamespaceRef != nil:
			namespaceID, srcErr := bindingKVNamespace(ctx, c, ws, b)
			if srcErr != nil {
				return srcErr
			}
			kind, value, hashed = "kvNamespace", namespaceID, namespaceID
		case b.NamespaceID != nil:
			kind, value, hashed = "kvNamespace", *b.NamespaceID, *b.NamespaceID
		case b.R2BucketRef != nil:
			bucketName, jurisdiction, srcErr := bindingR2Bucket(ctx, c, ws, b)
			if srcErr != nil {
				return srcErr
			}
			kind, value, hashed = "r2Bucket", bucketName, bucketName
			if jurisdiction != "" {
				// Only then, so that a binding in the default jurisdiction
				// keeps the hash earlier releases stored, and is not uploaded
				// again.
				refs[workerBindingJurisdiction(b.Name)] = jurisdiction
				hashed += " jurisdiction=" + jurisdiction
			}
		case b.BucketName != nil:
			kind, value, hashed = "r2Bucket", *b.BucketName, *b.BucketName
		case b.SecretKeyRef != nil:
			secret, version, srcErr := bindingSecret(ctx, c, ws.Namespace, b)
			if srcErr != nil {
				return srcErr
			}
			kind, value, hashed = "secretText", secret, version
		}
		refs[workerBindingValue(b.Name)] = value
		_, _ = fmt.Fprintf(h, "binding=%q type=%q value=%q\n", b.Name, kind, hashed)
	}
	refs[workerHashValue] = hex.EncodeToString(h.Sum(nil))
	return nil
}

// workerUpload builds the upload from what resolveWorkerUpload gave.
func workerUpload(ws *cloudflarev1alpha1.WorkerScript, refs map[string]string) workerScriptUpload {
	bindings := make([]workers.ScriptUpdateParamsMetadataBindingUnion, 0, len(ws.Spec.Bindings))
	for _, b := range ws.Spec.Bindings {
		bindings = append(bindings, workerBinding(b, refs))
	}
	var metadata workers.ScriptUpdateParamsMetadata
	metadata.Bindings.Value, metadata.Bindings.Present = bindings, true
	if ws.Spec.CompatibilityDate != "" {
		metadata.CompatibilityDate.Value, metadata.CompatibilityDate.Present = ws.Spec.CompatibilityDate, true
	}
	if len(ws.Spec.CompatibilityFlags) > 0 {
		metadata.CompatibilityFlags.Value, metadata.CompatibilityFlags.Present = ws.Spec.CompatibilityFlags, true
	}
	module := refs[workerFormatValue] == cloudflarev1alpha1.WorkerFormatModule
	if module {
		metadata.MainModule.Value, metadata.MainModule.Present = workerModulePart, true
	} else {
		metadata.BodyPart.Value, metadata.BodyPart.Present = workerScriptPart, true
	}
	return workerScriptUpload{metadata: metadata, script: refs[workerScriptValue], module: module}
}

// workerBinding is b, a binding of a kind its fields tell, in the upload.
func workerBinding(b cloudflarev1alpha1.WorkerBinding,
	refs map[string]string) workers.ScriptUpdateParamsMetadataBindingUnion {
	b = withAPINames(b)
	value := refs[workerBindingValue(b.Name)]
	switch {
	case b.KVNamespaceRef != nil, b.NamespaceID != nil:
		var kv workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindKVNamespace
		kv.Name.Value, kv.Name.Present = b.Name, true
		kv.Type.Value, kv.Type.Present = workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindKVNamespaceTypeKVNamespace, true
		kv.NamespaceID.Value, kv.NamespaceID.Present = value, true
		return kv
	case b.R2BucketRef != nil, b.BucketName != nil:
		var r2 workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2Bucket
		r2.Name.Value, r2.Name.Present = b.Name, true
		r2.Type.Value, r2.Type.Present = workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2BucketTypeR2Bucket, true
		r2.BucketName.Value, r2.BucketName.Present = value, true
		if jurisdiction := refs[workerBindingJurisdiction(b.Name)]; jurisdiction != "" {
			r2.Jurisdiction.Value = workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindR2BucketJurisdiction(jurisdiction)
			r2.Jurisdiction.Present = true
		}
		return r2
	case b.SecretKeyRef != nil:
		var secret workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretText
		secret.Name.Value, secret.Name.Present = b.Name, true
		secret.Type.Value, secret.Type.Present = workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindSecretTextTypeSecretText, true
		secret.Text.Value, secret.Text.Present = value, true
		return secret
	default: // text, as the CRD lets a binding set exactly one source.
		var text workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainText
		text.Name.Value, text.Name.Present = b.Name, true
		text.Type.Value, text.Type.Present = workers.ScriptUpdateParamsMetadataBindingsWorkersBindingKindPlainTextTypePlainText, true
		text.Text.Value, text.Text.Present = value, true
		return text
	}
}

// withAPINames returns b with its deprecated fields under the names they stand
// for, which the CRD refuses to see set together (#194). The hash keeps its
// labels, so renaming a field uploads nothing.
func withAPINames(b cloudflarev1alpha1.WorkerBinding) cloudflarev1alpha1.WorkerBinding {
	b.Text = cmp.Or(b.Text, b.PlainText)
	b.NamespaceID = cmp.Or(b.NamespaceID, b.KVNamespaceID)
	b.BucketName = cmp.Or(b.BucketName, b.R2BucketName)
	b.PlainText, b.KVNamespaceID, b.R2BucketName = nil, nil, nil
	return b
}

// scriptSource returns the Worker code from spec.script or the referenced ConfigMap.
func scriptSource(ctx context.Context, c client.Client, ws *cloudflarev1alpha1.WorkerScript) (string, *conditionError) {
	if ws.Spec.Script != nil {
		return *ws.Spec.Script, nil
	}
	ref := ws.Spec.ScriptConfigMapRef
	cm := &corev1.ConfigMap{}
	if err := c.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: ws.Namespace}, cm); err != nil {
		return "", &conditionError{
			Reason:  "ScriptConfigMapNotFound",
			Message: fmt.Sprintf("ConfigMap %s/%s not found: %v", ws.Namespace, ref.Name, err),
		}
	}
	script, ok := cm.Data[ref.Key]
	if !ok || script == "" {
		return "", &conditionError{
			Reason:  "ScriptKeyMissing",
			Message: fmt.Sprintf("Key %q not found or empty in ConfigMap %s/%s", ref.Key, ws.Namespace, ref.Name),
		}
	}
	return script, nil
}

// bindingKVNamespace returns the Cloudflare namespace ID of the KVNamespace a
// kvNamespaceRef binding names. It must be ready and use the Worker's account:
// a Worker can only bind namespaces in its own account.
func bindingKVNamespace(ctx context.Context, c client.Client, ws *cloudflarev1alpha1.WorkerScript,
	b cloudflarev1alpha1.WorkerBinding) (string, *conditionError) {
	ref := b.KVNamespaceRef
	kv := &cloudflarev1alpha1.KVNamespace{}
	if condErr := getReference(ctx, c, types.NamespacedName{Name: ref.Name, Namespace: ws.Namespace}, kv,
		fmt.Sprintf("KVNamespace %q for binding %q", ref.Name, b.Name), "KVNamespaceNotFound"); condErr != nil {
		return "", condErr
	}
	if kv.Spec.AccountRef.Name != ws.Spec.AccountRef.Name {
		return "", &conditionError{
			Reason: reasonAccountMismatch,
			Message: fmt.Sprintf("KVNamespace %q for binding %q uses CloudflareAccount %q but this Worker uses %q",
				kv.Name, b.Name, kv.Spec.AccountRef.Name, ws.Spec.AccountRef.Name),
		}
	}
	if !isKVNamespaceReady(kv) {
		return "", &conditionError{
			Reason:  "KVNamespaceNotReady",
			Message: fmt.Sprintf("KVNamespace %q for binding %q is not ready", kv.Name, b.Name),
		}
	}
	return kv.Status.CloudflareMetadata.NamespaceID, nil
}

// isKVNamespaceReady reports whether kv is Ready and has a namespace ID.
func isKVNamespaceReady(kv *cloudflarev1alpha1.KVNamespace) bool {
	return kv.Status.CloudflareMetadata.NamespaceID != "" && isReady(kv)
}

// boundKVNamespaces returns the names of the KVNamespaces ws binds through
// kvNamespaceRef.
func boundKVNamespaces(ws *cloudflarev1alpha1.WorkerScript) []string {
	var names []string
	for _, b := range ws.Spec.Bindings {
		if b.KVNamespaceRef != nil {
			names = append(names, b.KVNamespaceRef.Name)
		}
	}
	return names
}

// r2DefaultJurisdiction is the jurisdiction of the R2 buckets a Worker binds
// by name alone.
const r2DefaultJurisdiction = "default"

// bindingR2Bucket returns the bucket name of the R2Bucket an r2BucketRef
// binding names, and its jurisdiction when it is not the default one. It must
// be ready (Cloudflare refuses an upload bound to a missing bucket) and use the
// Worker's account. The binding goes by name, so a recreated bucket needs no
// re-upload (verified live).
func bindingR2Bucket(ctx context.Context, c client.Client, ws *cloudflarev1alpha1.WorkerScript,
	b cloudflarev1alpha1.WorkerBinding) (name, jurisdiction string, condErr *conditionError) {
	ref := b.R2BucketRef
	bucket := &cloudflarev1alpha1.R2Bucket{}
	if condErr := getReference(ctx, c, types.NamespacedName{Name: ref.Name, Namespace: ws.Namespace}, bucket,
		fmt.Sprintf("R2Bucket %q for binding %q", ref.Name, b.Name), "R2BucketNotFound"); condErr != nil {
		return "", "", condErr
	}
	if bucket.Spec.AccountRef.Name != ws.Spec.AccountRef.Name {
		return "", "", &conditionError{
			Reason: reasonAccountMismatch,
			Message: fmt.Sprintf("R2Bucket %q for binding %q uses CloudflareAccount %q but this Worker uses %q",
				bucket.Name, b.Name, bucket.Spec.AccountRef.Name, ws.Spec.AccountRef.Name),
		}
	}
	if !isReady(bucket) {
		return "", "", &conditionError{
			Reason:  "R2BucketNotReady",
			Message: fmt.Sprintf("R2Bucket %q for binding %q is not ready", bucket.Name, b.Name),
		}
	}
	if j := bucket.Spec.Jurisdiction; j != r2DefaultJurisdiction {
		jurisdiction = j
	}
	return bucket.Spec.Name, jurisdiction, nil
}

// boundR2Buckets returns the names of the R2Buckets ws binds through
// r2BucketRef.
func boundR2Buckets(ws *cloudflarev1alpha1.WorkerScript) []string {
	var names []string
	for _, b := range ws.Spec.Bindings {
		if b.R2BucketRef != nil {
			names = append(names, b.R2BucketRef.Name)
		}
	}
	return names
}

// bindingSecret returns the value of a secret binding and a version string
// (UID, resourceVersion and key) that changes whenever the value can.
//
// It refuses a CloudflareAccount's token Secret, before reading it: whoever
// writes a Worker's code can have it hand out what it binds, and the right to
// apply a WorkerScript is not the right to read the account's API token. A
// Secret no account names anymore is refused while it keeps the finalizer of
// one that did, since it may still hold a token.
func bindingSecret(ctx context.Context, c client.Client, namespace string,
	b cloudflarev1alpha1.WorkerBinding) (string, string, *conditionError) {
	ref := b.SecretKeyRef
	if condErr := secretNamespaceNotAllowed(ctx, fmt.Sprintf("Secret %q for binding %q", ref.Name, b.Name),
		namespace); condErr != nil {
		return "", "", condErr
	}
	tokenSecret := &conditionError{
		Reason: "BindingSecretNotAllowed",
		Message: fmt.Sprintf("Secret %s/%s for binding %q holds a CloudflareAccount's API token, which a Worker may "+
			"not bind: keep the binding's value in a Secret of its own", namespace, ref.Name, b.Name),
	}
	named, err := isTokenSecret(ctx, c, corev1.SecretReference{Name: ref.Name, Namespace: namespace})
	if err != nil {
		return "", "", &conditionError{
			Reason: tokenSecret.Reason,
			Message: fmt.Sprintf("Cannot tell whether Secret %s/%s for binding %q holds a CloudflareAccount's API "+
				"token: %v", namespace, ref.Name, b.Name, err),
			retry: true,
		}
	}
	if named {
		return "", "", tokenSecret
	}
	secret := &corev1.Secret{}
	if err := c.Get(ctx, types.NamespacedName{Name: ref.Name, Namespace: namespace}, secret); err != nil {
		return "", "", &conditionError{
			Reason:  "BindingSecretNotFound",
			Message: fmt.Sprintf("Secret %s/%s for binding %q not found: %v", namespace, ref.Name, b.Name, err),
		}
	}
	if controllerutil.ContainsFinalizer(secret, tokenSecretFinalizer) {
		return "", "", tokenSecret
	}
	value, ok := secret.Data[ref.Key]
	if !ok || len(value) == 0 {
		return "", "", &conditionError{
			Reason:  "BindingSecretKeyMissing",
			Message: fmt.Sprintf("Key %q not found or empty in Secret %s/%s for binding %q", ref.Key, namespace, ref.Name, b.Name),
		}
	}
	return string(value), fmt.Sprintf("%s/%s/%s", secret.UID, secret.ResourceVersion, ref.Key), nil
}

// watchWorkerSources watches the ConfigMaps holding script code, the Secrets
// behind secret bindings, and the KVNamespaces and R2Buckets behind namespace
// and bucket bindings, so a change to any of them re-triggers the Workers that
// use it.
func watchWorkerSources(b *builder.Builder, c client.Client) *builder.Builder {
	r := &WorkerScriptReconciler{Client: c}
	return b.
		Watches(&corev1.ConfigMap{}, handler.EnqueueRequestsFromMapFunc(r.workersForConfigMap)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.workersForSecret)).
		Watches(&cloudflarev1alpha1.KVNamespace{}, handler.EnqueueRequestsFromMapFunc(r.workersBinding(boundKVNamespaces))).
		Watches(&cloudflarev1alpha1.R2Bucket{}, handler.EnqueueRequestsFromMapFunc(r.workersBinding(boundR2Buckets)))
}

// workersMatching returns a reconcile.Request for every WorkerScript in
// namespace (all namespaces when empty) for which match returns true.
func (r *WorkerScriptReconciler) workersMatching(
	ctx context.Context,
	namespace string,
	match func(*cloudflarev1alpha1.WorkerScript) bool,
) []reconcile.Request {
	return reconciler.RequestsWhere(ctx, r.Client, &cloudflarev1alpha1.WorkerScriptList{},
		[]client.ListOption{client.InNamespace(namespace)}, match)
}

// workersForConfigMap maps a ConfigMap event to the WorkerScripts reading their code from it.
func (r *WorkerScriptReconciler) workersForConfigMap(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.workersMatching(ctx, obj.GetNamespace(), func(ws *cloudflarev1alpha1.WorkerScript) bool {
		return ws.Spec.ScriptConfigMapRef != nil && ws.Spec.ScriptConfigMapRef.Name == obj.GetName()
	})
}

// workersForSecret maps a Secret event to the WorkerScripts with a secret binding read from it.
func (r *WorkerScriptReconciler) workersForSecret(ctx context.Context, obj client.Object) []reconcile.Request {
	return r.workersMatching(ctx, obj.GetNamespace(), func(ws *cloudflarev1alpha1.WorkerScript) bool {
		for _, b := range ws.Spec.Bindings {
			if b.SecretKeyRef != nil && b.SecretKeyRef.Name == obj.GetName() {
				return true
			}
		}
		return false
	})
}

// workersBinding maps an event of a resource that bound names, such as
// boundKVNamespaces, to the WorkerScripts that bind it.
func (r *WorkerScriptReconciler) workersBinding(bound func(*cloudflarev1alpha1.WorkerScript) []string) handler.MapFunc {
	return func(ctx context.Context, obj client.Object) []reconcile.Request {
		return r.workersMatching(ctx, obj.GetNamespace(), func(ws *cloudflarev1alpha1.WorkerScript) bool {
			return slices.Contains(bound(ws), obj.GetName())
		})
	}
}
