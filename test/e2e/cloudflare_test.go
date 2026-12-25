/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package e2e

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/cloudflare/cloudflare-go/v7/custom_hostnames"
	"github.com/cloudflare/cloudflare-go/v7/d1"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/kv"
	"github.com/cloudflare/cloudflare-go/v7/managed_transforms"
	"github.com/cloudflare/cloudflare-go/v7/option"
	"github.com/cloudflare/cloudflare-go/v7/r2"
	"github.com/cloudflare/cloudflare-go/v7/rules"
	"github.com/cloudflare/cloudflare-go/v7/rulesets"
	"github.com/cloudflare/cloudflare-go/v7/workers"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/config"

	cloudflarev1alpha1 "github.com/JonathanGraniero/kflare/api/v1alpha1"
	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
	"github.com/JonathanGraniero/kflare/pkg/reconciler"
	"github.com/JonathanGraniero/kflare/test/gitopshealth"
	"github.com/JonathanGraniero/kflare/test/utils"
)

const (
	// e2eNamespace holds the namespaced resources the Cloudflare specs create.
	e2eNamespace = "kflare-e2e"
	// workerSecretName is the Secret the WorkerScript binds a value of.
	workerSecretName = "worker-secret"

	// customRulesPhase, rateLimitPhase and managedPhase are the Rulesets
	// phases of WAF custom rules, rate limiting rules and managed ruleset
	// deployments.
	customRulesPhase = "http_request_firewall_custom"
	rateLimitPhase   = "http_ratelimit"
	managedPhase     = "http_request_firewall_managed"

	// urlRewritePhase, requestHeadersPhase and responseHeadersPhase are the
	// Rulesets phases of TransformRules of type urlRewrite, requestHeaders and
	// responseHeaders.
	urlRewritePhase      = "http_request_transform"
	requestHeadersPhase  = "http_request_late_transform"
	responseHeadersPhase = "http_response_headers_transform"

	// redirectPhase is the Rulesets phase of RedirectRules, single redirects.
	redirectPhase = "http_request_dynamic_redirect"

	// cachePhase is the Rulesets phase of CacheRules.
	cachePhase = "http_request_cache_settings"

	// configurationPhase is the Rulesets phase of ConfigurationRules.
	configurationPhase = "http_config_settings"

	// originPhase is the Rulesets phase of OriginRules.
	originPhase = "http_request_origin"

	// freeManagedRulesetID is the Cloudflare Free Managed Ruleset, the
	// managed ruleset a Free zone can deploy.
	freeManagedRulesetID = "77454fe2d30c4220b5701f6fdfb893ba"

	// e2eTimeout bounds each wait for the manager or Cloudflare to converge.
	e2eTimeout = 2 * time.Minute
	e2ePoll    = 2 * time.Second
)

// keptEntrypointPhases are the phases the specs write rules in whose entry
// point kflare creates when the zone has none and, as Cloudflare does, leaves
// in place once its last rule is gone. managedPhase is not one of them: kflare
// deletes that entry point itself.
var keptEntrypointPhases = []string{
	customRulesPhase, rateLimitPhase, urlRewritePhase, requestHeadersPhase, responseHeadersPhase,
	redirectPhase, cachePhase, configurationPhase, originPhase,
}

// These specs drive the deployed manager against the real Cloudflare API.
// They run only when CF_API_TOKEN and CF_ACCOUNT_ID are set. The Zone and
// DNSRecord specs also need CF_E2E_ZONE: an existing zone the token can
// edit. It is adopted with deletion-policy retain, so it is never deleted or
// changed; only records named kflare-e2e-<run>.<zone> are created in it.
//
// Every Cloudflare object is named after a random run ID and removed again
// by the specs, or by the cleanup below if a spec fails part-way. The rule
// specs need room in CF_E2E_ZONE: a Free zone allows one rate limiting rule,
// so the zone must hold no other, and two runs cannot share the zone at once.
// Likewise a Free account holds one IP list, so it must hold no other, and a
// zone deploys a managed ruleset at most once, so no rule in the zone may
// deploy the Free Managed Ruleset already. The ManagedTransform spec turns
// some of the zone's managed transforms on and then all of them off, so they
// must all be off before the run, and the ZoneSettings spec writes a few zone
// settings and then back, so nobody may have configured those (e2eZoneSettings).
//
// A phase's entry point that the run's rules made is deleted after them, if
// it is empty then; one the zone already had is left as it is.
//
// The CustomHostname spec also needs CF_E2E_CUSTOM_HOSTNAME_DOMAIN, a domain
// outside CF_E2E_ZONE under which it adds kflare-e2e-<run>.<domain> to the
// zone, which must have Cloudflare for SaaS with a fallback origin. Nobody
// creates the hostname's records, so it stays pending; the spec deletes it.
//
// Each status the specs wait for is also judged with the health checks
// docs/deploy.md gives Argo CD and Flux, run as those tools run them
// (test/gitopshealth), so that the checks are tested on what kflare writes
// against Cloudflare itself: Healthy and Current once a resource is Ready for
// its current generation, Degraded and Failed for a refusal or an object that
// exists without an adoption policy.
var _ = Describe("Cloudflare", Ordered, Label("cloudflare"), func() {
	var (
		ctx       = context.Background()
		k8s       client.Client
		cfAPI     *cloudflareAPI
		accountID string
		zoneName  string
		// The cloudflare-go v7 services kflare calls for the kinds the specs
		// check field by field.
		databases   *d1.DatabaseService
		buckets     *r2.BucketService
		ruleService *rulesets.RuleService
		transforms  *managed_transforms.ManagedTransformService
		hostnames   *custom_hostnames.CustomHostnameService
		// gitops holds the health checks docs/deploy.md gives Argo CD and Flux.
		gitops *gitopshealth.Checks

		accountKey, tunnelKey, tunnelConfigKey, workerKey, zoneKey, recordKey client.ObjectKey
		tunnelRecordKey                                                       client.ObjectKey
		routeKey, exclusionKey, kvKey, bucketKey, euBucketKey, wafKey         client.ObjectKey
		wafSkipKey                                                            client.ObjectKey
		rateLimitKey, listKey, listRuleKey, managedKey, d1Key                 client.ObjectKey
		urlRewriteKey, requestHeadersKey, responseHeadersKey, redirectKey     client.ObjectKey
		cacheKey, configurationKey, originKey, managedTransformKey            client.ObjectKey
		customHostnameKey, zoneSettingsKey                                    client.ObjectKey

		tunnelID, zoneID, recordID, routeID, exclusionID, kvNamespaceID, listID, databaseID string
		tunnelRecordID                                                                      string
		// transformsTurnedOn is set once the run may have turned the zone's
		// managed transforms on, having found them all off.
		transformsTurnedOn bool
		// zoneSettingsWritten is set once the run may have written the zone
		// settings of e2eZoneSettings, having found them unconfigured.
		zoneSettingsWritten bool
		// newEntrypointPhases are the phases in which the zone had no entry
		// point before the run's first rule, so that one found there
		// afterwards is the run's.
		newEntrypointPhases []string
	)

	// resourceName is the name of every Cloudflare object this run creates.
	resourceName := func() string { return "kflare-e2e-" + run }
	recordName := func() string { return resourceName() + "." + zoneName }
	tunnelRecordName := func() string { return resourceName() + "-tunnel." + zoneName }
	exampleTunnelName := func() string { return exampleNamespace() + "-hello" }
	exampleHostname := func() string { return resourceName() + "-hello." + zoneName }
	// listName is the name of the run's IP list: list names allow no hyphens.
	listName := func() string { return "kflare_e2e_" + run }

	// expectGitOpsHealth checks the health Argo CD and Flux give obj, as the
	// manager left it, with the health checks docs/deploy.md gives them:
	// argoCD for Argo CD, and flux for Flux.
	expectGitOpsHealth := func(g Gomega, obj client.Object, argoCD, flux string) {
		health, err := gitops.ArgoCD(obj)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(health.Status).To(Equal(argoCD), "Argo CD's health, with the message %q", health.Message)
		status, err := gitops.Flux(obj)
		g.Expect(err).NotTo(HaveOccurred())
		g.Expect(status).To(Equal(flux), "Flux's status")
	}

	// expectReady waits until obj, re-read through key, reports Ready=True for
	// its current generation, and checks that Argo CD and Flux take it for
	// Healthy and Current.
	expectReady := func(key client.ObjectKey, obj client.Object, conditions func() []metav1.Condition) {
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, key, obj)).To(Succeed())
			ready := meta.FindStatusCondition(conditions(), cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s: %s", ready.Reason, ready.Message)
			g.Expect(ready.ObservedGeneration).To(Equal(obj.GetGeneration()), "Ready is for an earlier generation")
			expectGitOpsHealth(g, obj, gitopshealth.ArgoCDHealthy, gitopshealth.FluxCurrent)
		}, e2eTimeout, e2ePoll).Should(Succeed())
	}

	// expectNotReady waits until obj, re-read through key, reports Ready=False
	// with reason for its current generation, and checks the health Argo CD
	// and Flux give it: argoCD and flux.
	expectNotReady := func(key client.ObjectKey, obj client.Object, conditions func() []metav1.Condition,
		reason, argoCD, flux string) {
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, key, obj)).To(Succeed())
			ready := meta.FindStatusCondition(conditions(), cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse), "%s: %s", ready.Reason, ready.Message)
			g.Expect(ready.Reason).To(Equal(reason), ready.Message)
			g.Expect(ready.ObservedGeneration).To(Equal(obj.GetGeneration()), "Ready is for an earlier generation")
			expectGitOpsHealth(g, obj, argoCD, flux)
		}, e2eTimeout, e2ePoll).Should(Succeed())
	}

	// annotate merges annotations into obj's.
	annotate := func(obj client.Object, annotations map[string]string) {
		patch := client.MergeFrom(obj.DeepCopyObject().(client.Object))
		merged := obj.GetAnnotations()
		if merged == nil {
			merged = map[string]string{}
		}
		maps.Copy(merged, annotations)
		obj.SetAnnotations(merged)
		Expect(k8s.Patch(ctx, obj, patch)).To(Succeed())
	}

	// expectGone waits until the object at key no longer exists.
	// getBucket reads the bucket of the run's name in jurisdiction.
	getBucket := func(jurisdiction r2.BucketGetParamsCfR2Jurisdiction) (*r2.Bucket, error) {
		var params r2.BucketGetParams
		params.AccountID.Value, params.AccountID.Present = accountID, true
		params.CfR2Jurisdiction.Value, params.CfR2Jurisdiction.Present = jurisdiction, true
		return buckets.Get(ctx, resourceName(), params)
	}

	expectGone := func(key client.ObjectKey, obj client.Object) {
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, key, obj))
		}, e2eTimeout, e2ePoll).Should(BeTrue(), "%s still exists", key)
	}

	BeforeAll(func() {
		if upgradeFrom() != "" {
			Skip("KFLARE_E2E_UPGRADE_FROM is set: the suite runs only the upgrade specs")
		}
		token := os.Getenv("CF_API_TOKEN")
		accountID = os.Getenv("CF_ACCOUNT_ID")
		if token == "" || accountID == "" {
			Skip("CF_API_TOKEN and CF_ACCOUNT_ID are not set")
		}
		zoneName = os.Getenv("CF_E2E_ZONE")

		By("using run ID " + run)

		root, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		gitops, err = gitopshealth.Load(root)
		Expect(err).NotTo(HaveOccurred())

		scheme := runtime.NewScheme()
		Expect(clientgoscheme.AddToScheme(scheme)).To(Succeed())
		Expect(cloudflarev1alpha1.AddToScheme(scheme)).To(Succeed())
		k8s, err = client.New(config.GetConfigOrDie(), client.Options{Scheme: scheme})
		Expect(err).NotTo(HaveOccurred())

		cfAPI = newCloudflareAPI(token, accountID)
		cfClient, err := cfpkg.New(token)
		Expect(err).NotTo(HaveOccurred())
		databases = d1.NewDatabaseService(cfClient.V7Options()...)
		buckets = r2.NewBucketService(cfClient.V7Options()...)
		ruleService = rulesets.NewRuleService(cfClient.V7Options()...)
		transforms = managed_transforms.NewManagedTransformService(cfClient.V7Options()...)
		hostnames = custom_hostnames.NewCustomHostnameService(cfClient.V7Options()...)

		accountKey = client.ObjectKey{Name: resourceName()}
		tunnelKey = client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel"}
		tunnelConfigKey = client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-config"}
		workerKey = client.ObjectKey{Namespace: e2eNamespace, Name: "worker"}
		zoneKey = client.ObjectKey{Namespace: e2eNamespace, Name: "zone"}
		recordKey = client.ObjectKey{Namespace: e2eNamespace, Name: "record"}
		tunnelRecordKey = client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-record"}
		routeKey = client.ObjectKey{Namespace: e2eNamespace, Name: "route"}
		exclusionKey = client.ObjectKey{Namespace: e2eNamespace, Name: "route-exclusion"}
		kvKey = client.ObjectKey{Namespace: e2eNamespace, Name: "kv"}
		bucketKey = client.ObjectKey{Namespace: e2eNamespace, Name: "bucket"}
		euBucketKey = client.ObjectKey{Namespace: e2eNamespace, Name: "bucket-eu"}
		wafKey = client.ObjectKey{Namespace: e2eNamespace, Name: "waf-block"}
		wafSkipKey = client.ObjectKey{Namespace: e2eNamespace, Name: "waf-skip"}
		rateLimitKey = client.ObjectKey{Namespace: e2eNamespace, Name: "rate-limit"}
		listKey = client.ObjectKey{Namespace: e2eNamespace, Name: "ip-list"}
		listRuleKey = client.ObjectKey{Namespace: e2eNamespace, Name: "waf-list"}
		managedKey = client.ObjectKey{Namespace: e2eNamespace, Name: "managed-ruleset"}
		d1Key = client.ObjectKey{Namespace: e2eNamespace, Name: "d1"}
		urlRewriteKey = client.ObjectKey{Namespace: e2eNamespace, Name: "url-rewrite"}
		requestHeadersKey = client.ObjectKey{Namespace: e2eNamespace, Name: "request-headers"}
		responseHeadersKey = client.ObjectKey{Namespace: e2eNamespace, Name: "response-headers"}
		redirectKey = client.ObjectKey{Namespace: e2eNamespace, Name: "redirect"}
		cacheKey = client.ObjectKey{Namespace: e2eNamespace, Name: "cache"}
		configurationKey = client.ObjectKey{Namespace: e2eNamespace, Name: "configuration"}
		originKey = client.ObjectKey{Namespace: e2eNamespace, Name: "origin"}
		managedTransformKey = client.ObjectKey{Namespace: e2eNamespace, Name: "managed-transform"}
		zoneSettingsKey = client.ObjectKey{Namespace: e2eNamespace, Name: "zone-settings"}
		customHostnameKey = client.ObjectKey{Namespace: e2eNamespace, Name: "custom-hostname"}

		DeferCleanup(func() {
			By("removing anything this run left behind in Cloudflare")
			cleanupCloudflare(ctx, cfAPI, resourceName(), zoneID,
				[]string{recordName(), tunnelRecordName(), exampleHostname()}, routeIDs(routeID, exclusionID))
			cleanupTunnel(ctx, cfAPI, exampleTunnelName())
			if kvNamespaceID != "" {
				err := cfAPI.deleteKVNamespace(ctx, kvNamespaceID)
				if err != nil && !cfpkg.IsNotFound(err) {
					GinkgoWriter.Printf("cleanup: deleting KV namespace %s: %v\n", kvNamespaceID, err)
				}
			}
			// R2 is off: the test account's R2 subscription was cancelled (2026-11-17). Uncomment once it is paid for
			// again, with the other R2 lines marked "R2 is off" in this file and upgrade_test.go.
			// for _, jurisdiction := range []r2.BucketDeleteParamsCfR2Jurisdiction{
			// 	r2.BucketDeleteParamsCfR2JurisdictionDefault, r2.BucketDeleteParamsCfR2JurisdictionEu,
			// } {
			// 	var params r2.BucketDeleteParams
			// 	params.AccountID.Value, params.AccountID.Present = accountID, true
			// 	params.CfR2Jurisdiction.Value, params.CfR2Jurisdiction.Present = jurisdiction, true
			// 	_, err := buckets.Delete(ctx, resourceName(), params)
			// 	if err != nil && !cfpkg.IsNotFound(err) {
			// 		GinkgoWriter.Printf("cleanup: deleting R2 bucket %s (%s): %v\n", resourceName(), jurisdiction, err)
			// 	}
			// }
			cleanupD1Database(ctx, cfAPI, resourceName())
			if zoneID != "" {
				cleanupRules(ctx, cfAPI, ruleService, zoneID, customRulesPhase, ruleRef("WAFCustomRule", wafKey),
					ruleRef("WAFCustomRule", wafSkipKey), ruleRef("WAFCustomRule", listRuleKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, rateLimitPhase, ruleRef("RateLimitRule", rateLimitKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, managedPhase, ruleRef("ManagedRuleset", managedKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, urlRewritePhase, ruleRef("TransformRule", urlRewriteKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, requestHeadersPhase,
					ruleRef("TransformRule", requestHeadersKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, responseHeadersPhase,
					ruleRef("TransformRule", responseHeadersKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, redirectPhase, ruleRef("RedirectRule", redirectKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, cachePhase, ruleRef("CacheRule", cacheKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, configurationPhase,
					ruleRef("ConfigurationRule", configurationKey))
				cleanupRules(ctx, cfAPI, ruleService, zoneID, originPhase, ruleRef("OriginRule", originKey))
				// An entry point in the managed phase, even an empty one,
				// stops Cloudflare's default deployment of the Free Managed
				// Ruleset; deleting it restores the zone as found.
				cleanupEmptyEntrypoint(ctx, cfAPI, zoneID, managedPhase)
				// kflare leaves the other phases' entry points in place, so
				// the run deletes those its rules made.
				for _, phase := range newEntrypointPhases {
					cleanupEmptyEntrypoint(ctx, cfAPI, zoneID, phase)
				}
				if transformsTurnedOn {
					cleanupManagedTransforms(ctx, transforms, zoneID)
				}
				if zoneSettingsWritten {
					cleanupZoneSettings(ctx, cfAPI, zoneID)
				}
			}
			// After the rules: Cloudflare does not delete a list a rule uses.
			cleanupList(ctx, cfAPI, listName())
		})

		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: e2eNamespace}}
		Expect(client.IgnoreAlreadyExists(k8s.Create(ctx, ns))).To(Succeed())
		Expect(k8s.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "cloudflare-token", Namespace: e2eNamespace},
			StringData: map[string]string{"CF_API_TOKEN": token},
		})).To(Succeed())
		Expect(k8s.Create(ctx, &cloudflarev1alpha1.CloudflareAccount{
			ObjectMeta: metav1.ObjectMeta{Name: accountKey.Name},
			Spec: cloudflarev1alpha1.CloudflareAccountSpec{
				AccountID: accountID,
				TokenSecretRef: cloudflarev1alpha1.SecretReference{
					Name: "cloudflare-token", Namespace: e2eNamespace, Key: "CF_API_TOKEN",
				},
			},
		})).To(Succeed())
	})

	It("validates the account", func() {
		account := &cloudflarev1alpha1.CloudflareAccount{}
		expectReady(accountKey, account, func() []metav1.Condition { return account.Status.Conditions })
		Expect(account.Status.AccountName).NotTo(BeEmpty())

		By("recording the token's status and expiry as Cloudflare reports them")
		status, expiresOn := verifyToken(ctx, os.Getenv("CF_API_TOKEN"), accountID)
		Expect(status).To(Equal(string(cfpkg.TokenActive)))
		Expect(account.Status.TokenStatus).To(Equal(status))
		if expiresOn == "" {
			Expect(account.Status.TokenExpiresAt).To(BeNil())
		} else {
			Expect(account.Status.TokenExpiresAt).NotTo(BeNil())
			Expect(account.Status.TokenExpiresAt.UTC().Format(time.RFC3339)).To(Equal(expiresOn))
		}

		By("showing the expiry in kubectl get")
		out, err := utils.Run(exec.Command("kubectl", "get", "cloudflareaccount", accountKey.Name))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("TOKEN EXPIRES"))
		if expiresOn != "" {
			Expect(string(out)).To(ContainSubstring(expiresOn))
		}
	})

	It("creates a Tunnel and writes its token Secret", func() {
		tunnel := &cloudflarev1alpha1.Tunnel{
			ObjectMeta: metav1.ObjectMeta{Name: tunnelKey.Name, Namespace: e2eNamespace},
			Spec: cloudflarev1alpha1.TunnelSpec{
				Name:       resourceName(),
				AccountRef: corev1.LocalObjectReference{Name: accountKey.Name},
				TunnelSpecExtras: cloudflarev1alpha1.TunnelSpecExtras{
					CredentialsSecretRef: cloudflarev1alpha1.TunnelCredentialsSecretReference{Name: "tunnel-token"},
				},
			},
		}
		Expect(k8s.Create(ctx, tunnel)).To(Succeed())
		expectReady(tunnelKey, tunnel, func() []metav1.Condition { return tunnel.Status.Conditions })
		tunnelID = tunnel.Status.CloudflareMetadata.TunnelID

		secret := &corev1.Secret{}
		Expect(k8s.Get(ctx, client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-token"}, secret)).To(Succeed())
		Expect(secret.Data).To(HaveKey(cloudflarev1alpha1.TunnelTokenKey))

		cfTunnel, err := cfAPI.tunnel(ctx, tunnelID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfTunnel.Name).To(Equal(resourceName()))
		Expect(cfTunnel.DeletedAt).To(BeZero())
	})

	It("pushes a TunnelConfiguration's ingress rules", func() {
		hostname := resourceName() + ".example.com"
		tc := &cloudflarev1alpha1.TunnelConfiguration{
			ObjectMeta: metav1.ObjectMeta{Name: tunnelConfigKey.Name, Namespace: e2eNamespace},
			Spec: cloudflarev1alpha1.TunnelConfigurationSpec{
				TunnelConfigurationSpecExtras: cloudflarev1alpha1.TunnelConfigurationSpecExtras{
					TunnelRef: corev1.LocalObjectReference{Name: tunnelKey.Name},
					Ingress: []cloudflarev1alpha1.TunnelIngressRule{
						{Hostname: hostname, Service: "http://localhost:8080",
							OriginRequest: &cloudflarev1alpha1.TunnelOriginRequest{
								ConnectTimeout: new(int64(10)), NoTLSVerify: new(false),
							}},
					},
				},
			},
		}
		Expect(k8s.Create(ctx, tc)).To(Succeed())
		expectReady(tunnelConfigKey, tc, func() []metav1.Condition { return tc.Status.Conditions })
		Expect(tc.Status.CloudflareMetadata.Version).To(BeNumerically(">", 0))

		cfConfig, err := cfAPI.tunnelConfiguration(ctx, tunnelID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfConfig.Config.Ingress).To(HaveLen(2))
		Expect(cfConfig.Config.Ingress[0].Hostname).To(Equal(hostname))
		// In seconds.
		Expect(cfConfig.Config.Ingress[0].OriginRequest.ConnectTimeout).To(Equal(int64(10)))
		Expect(cfConfig.Config.Ingress[1].Service).To(Equal("http_status:404"))

		By("re-triggering the reconcile and checking the configuration is not written to again")
		patch := client.MergeFrom(tc.DeepCopy())
		tc.SetAnnotations(map[string]string{"e2e.kflare.dev/touched": time.Now().Format(time.RFC3339)})
		Expect(k8s.Patch(ctx, tc, patch)).To(Succeed())
		Consistently(func(g Gomega) int64 {
			current, err := cfAPI.tunnelConfiguration(ctx, tunnelID)
			g.Expect(err).NotTo(HaveOccurred())
			return current.Version
		}, 15*time.Second, 3*time.Second).Should(Equal(cfConfig.Version))
	})

	It("creates a KVNamespace and renames it in place", func() {
		kv := &cloudflarev1alpha1.KVNamespace{
			ObjectMeta: objectMeta(kvKey),
			Spec: cloudflarev1alpha1.KVNamespaceSpec{
				AccountRef: corev1.LocalObjectReference{Name: accountKey.Name},
				Title:      resourceName(),
			},
		}
		Expect(k8s.Create(ctx, kv)).To(Succeed())
		expectReady(kvKey, kv, func() []metav1.Condition { return kv.Status.Conditions })
		kvNamespaceID = kv.Status.CloudflareMetadata.NamespaceID

		Expect(kvNamespaces(ctx, cfAPI)).To(HaveKeyWithValue(kvNamespaceID, resourceName()))

		By("changing the title, which renames the namespace and keeps its ID")
		patch := client.MergeFrom(kv.DeepCopy())
		kv.Spec.Title = resourceName() + "-renamed"
		Expect(k8s.Patch(ctx, kv, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, kvKey, kv)).To(Succeed())
			ready := meta.FindStatusCondition(kv.Status.Conditions, cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(kv.Generation), "the rename is not reconciled yet")
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s: %s", ready.Reason, ready.Message)
		}, e2eTimeout, e2ePoll).Should(Succeed())
		Expect(kv.Status.CloudflareMetadata.NamespaceID).To(Equal(kvNamespaceID))
		Expect(kvNamespaces(ctx, cfAPI)).To(HaveKeyWithValue(kvNamespaceID, resourceName()+"-renamed"))
	})

	It("creates an R2Bucket, changes its storage class in place, and keeps a bucket of its name in the EU "+
		"jurisdiction apart", func() {
		// R2 is off: the test account's R2 subscription was cancelled (2026-11-17). Remove this Skip once it is paid
		// for again.
		Skip("R2 is off on the test account")
		bucket := &cloudflarev1alpha1.R2Bucket{
			ObjectMeta: objectMeta(bucketKey),
			Spec: cloudflarev1alpha1.R2BucketSpec{
				AccountRef:   corev1.LocalObjectReference{Name: accountKey.Name},
				Name:         resourceName(),
				LocationHint: "weur",
			},
		}
		Expect(k8s.Create(ctx, bucket)).To(Succeed())
		expectReady(bucketKey, bucket, func() []metav1.Condition { return bucket.Status.Conditions })
		Expect(bucket.Status.CloudflareMetadata.BucketName).To(Equal(resourceName()))
		Expect(bucket.Status.CloudflareMetadata.Location).NotTo(BeEmpty())
		Expect(bucket.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.R2BucketIDLabel, resourceName()))

		cfBucket, err := getBucket(r2.BucketGetParamsCfR2JurisdictionDefault)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(cfBucket.Location)).To(Equal(bucket.Status.CloudflareMetadata.Location))
		Expect(cfBucket.Jurisdiction).To(Equal(r2.BucketJurisdictionDefault))
		Expect(cfBucket.StorageClass).To(Equal(r2.BucketStorageClassStandard), "the spec's default")

		By("changing its storage class in place")
		patch := client.MergeFrom(bucket.DeepCopy())
		bucket.Spec.StorageClass = "InfrequentAccess"
		Expect(k8s.Patch(ctx, bucket, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, bucketKey, bucket)).To(Succeed())
			ready := meta.FindStatusCondition(bucket.Status.Conditions, cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.ObservedGeneration).To(Equal(bucket.Generation), "the change is not reconciled yet")
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s: %s", ready.Reason, ready.Message)
		}, e2eTimeout, e2ePoll).Should(Succeed())
		cfBucket, err = getBucket(r2.BucketGetParamsCfR2JurisdictionDefault)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfBucket.StorageClass).To(Equal(r2.BucketStorageClassInfrequentAccess))
		Expect(cfBucket.CreationDate).To(Equal(bucket.Status.CloudflareMetadata.CreationDate), "the same bucket")

		By("creating a bucket of the same name in the EU jurisdiction, which is another bucket")
		euBucket := &cloudflarev1alpha1.R2Bucket{
			ObjectMeta: objectMeta(euBucketKey),
			Spec: cloudflarev1alpha1.R2BucketSpec{
				AccountRef:   corev1.LocalObjectReference{Name: accountKey.Name},
				Name:         resourceName(),
				Jurisdiction: "eu",
			},
		}
		Expect(k8s.Create(ctx, euBucket)).To(Succeed())
		expectReady(euBucketKey, euBucket, func() []metav1.Condition { return euBucket.Status.Conditions })
		Expect(euBucket.Annotations).NotTo(HaveKey(reconciler.AdoptedAnnotation), "kflare created it")
		cfEUBucket, err := getBucket(r2.BucketGetParamsCfR2JurisdictionEu)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfEUBucket.Jurisdiction).To(Equal(r2.BucketJurisdictionEu))
		Expect(cfEUBucket.CreationDate).To(Equal(euBucket.Status.CloudflareMetadata.CreationDate))
		Expect(cfEUBucket.CreationDate).NotTo(Equal(cfBucket.CreationDate))
	})

	It("creates a D1Database in a jurisdiction, and adopts the database by name only when asked to", func() {
		newDatabase := func() *cloudflarev1alpha1.D1Database {
			return &cloudflarev1alpha1.D1Database{
				ObjectMeta: objectMeta(d1Key),
				Spec: cloudflarev1alpha1.D1DatabaseSpec{
					AccountRef:   corev1.LocalObjectReference{Name: accountKey.Name},
					Name:         resourceName(),
					Jurisdiction: "eu",
				},
			}
		}
		getDatabase := func(id string) (*d1.D1, error) {
			var params d1.DatabaseGetParams
			params.AccountID.Value, params.AccountID.Present = accountID, true
			return databases.Get(ctx, id, params)
		}

		db := newDatabase()
		Expect(k8s.Create(ctx, db)).To(Succeed())
		expectReady(d1Key, db, func() []metav1.Condition { return db.Status.Conditions })
		databaseID = db.Status.CloudflareMetadata.DatabaseID
		Expect(databaseID).NotTo(BeEmpty())
		Expect(db.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.D1DatabaseIDLabel, databaseID))
		Expect(db.Status.CloudflareMetadata.Version).To(Equal("production"))

		cfDatabase, err := getDatabase(databaseID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfDatabase.Name).To(Equal(resourceName()))
		Expect(string(cfDatabase.Jurisdiction)).To(Equal("eu"))

		By("deleting it with the retain policy, which keeps the database")
		patch := client.MergeFrom(db.DeepCopy())
		db.Annotations = map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain}
		Expect(k8s.Patch(ctx, db, patch)).To(Succeed())
		Expect(k8s.Delete(ctx, db)).To(Succeed())
		expectGone(d1Key, &cloudflarev1alpha1.D1Database{})
		_, err = getDatabase(databaseID)
		Expect(err).NotTo(HaveOccurred(), "the retained database was deleted")

		By("creating a D1Database with the same name and no adoption policy, which leaves the database alone")
		db = newDatabase()
		Expect(k8s.Create(ctx, db)).To(Succeed())
		expectNotReady(d1Key, db, func() []metav1.Condition { return db.Status.Conditions }, "AlreadyExists",
			gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)
		Expect(db.Labels).NotTo(HaveKey(cloudflarev1alpha1.D1DatabaseIDLabel))
		Expect(d1DatabaseIDs(ctx, cfAPI, resourceName())).To(ConsistOf(databaseID))

		By("setting the adopt policy, which adopts the database through the list")
		annotate(db, map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
		expectReady(d1Key, db, func() []metav1.Condition { return db.Status.Conditions })
		Expect(db.Status.CloudflareMetadata.DatabaseID).To(Equal(databaseID), "a new database was created")
		Expect(db.Annotations).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))
		Expect(d1DatabaseIDs(ctx, cfAPI, resourceName())).To(ConsistOf(databaseID))

		By("deleting the D1Database that adopted it, without a deletion policy, which keeps the database")
		Expect(k8s.Delete(ctx, db)).To(Succeed())
		expectGone(d1Key, &cloudflarev1alpha1.D1Database{})
		_, err = getDatabase(databaseID)
		Expect(err).NotTo(HaveOccurred(), "the adopted database was deleted")

		By("adopting it once more with the delete policy, so the all-at-once deletion deletes it")
		db = newDatabase()
		db.Annotations = map[string]string{
			reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt,
			reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyDelete,
		}
		Expect(k8s.Create(ctx, db)).To(Succeed())
		expectReady(d1Key, db, func() []metav1.Condition { return db.Status.Conditions })
		Expect(db.Status.CloudflareMetadata.DatabaseID).To(Equal(databaseID))
	})

	// R2 is off: put back "and R2Bucket" and the ASSETS lines below once R2 is paid for again.
	It("uploads a WorkerScript bound to the KVNamespace and a Secret", func() {
		script := `export default { async fetch(request, env) { return new Response(env.GREETING); } };`
		greeting := "hello from kflare e2e"
		// A value of the run's own: Cloudflare never returns a secret's text,
		// so the spec checks the binding Cloudflare stored, not the value.
		Expect(k8s.Create(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: workerSecretName, Namespace: e2eNamespace},
			StringData: map[string]string{"api-key": "kflare-e2e-" + run},
		})).To(Succeed())
		worker := &cloudflarev1alpha1.WorkerScript{
			ObjectMeta: metav1.ObjectMeta{Name: workerKey.Name, Namespace: e2eNamespace},
			Spec: cloudflarev1alpha1.WorkerScriptSpec{
				AccountRef: corev1.LocalObjectReference{Name: accountKey.Name},
				WorkerScriptSpecExtras: cloudflarev1alpha1.WorkerScriptSpecExtras{
					Name:              resourceName(),
					Script:            &script,
					CompatibilityDate: "2024-09-23",
					Bindings: []cloudflarev1alpha1.WorkerBinding{
						{Name: "GREETING", PlainText: &greeting},
						{Name: "CACHE", KVNamespaceRef: &corev1.LocalObjectReference{Name: kvKey.Name}},
						{Name: "API_KEY", SecretKeyRef: &cloudflarev1alpha1.WorkerKeyReference{
							Name: workerSecretName, Key: "api-key"}},
						// {Name: "ASSETS", R2BucketRef: &corev1.LocalObjectReference{Name: bucketKey.Name}},
					},
				},
			},
		}
		Expect(k8s.Create(ctx, worker)).To(Succeed())
		expectReady(workerKey, worker, func() []metav1.Condition { return worker.Status.Conditions })
		Expect(worker.Status.CloudflareMetadata.ModifiedOn).NotTo(BeEmpty())

		Expect(workerNames(ctx, cfAPI)).To(ContainElement(resourceName()))
		type binding struct {
			Name        string `json:"name"`
			Type        string `json:"type"`
			NamespaceID string `json:"namespace_id"`
			BucketName  string `json:"bucket_name"`
		}
		var stored struct {
			Result struct {
				Bindings []binding `json:"bindings"`
			} `json:"result"`
		}
		var params workers.ScriptScriptAndVersionSettingGetParams
		params.AccountID.Value, params.AccountID.Present = accountID, true
		// Read into stored rather than v7's type, whose decoding panics on a
		// placement of {} (v7.16.0, "SetString on struct Value").
		_, err := cfAPI.scriptSettings.Get(ctx, resourceName(), params, option.WithResponseBodyInto(&stored))
		Expect(err).NotTo(HaveOccurred())
		Expect(stored.Result.Bindings).To(ContainElements(
			binding{Name: "CACHE", Type: "kv_namespace", NamespaceID: kvNamespaceID},
			binding{Name: "API_KEY", Type: "secret_text"},
			// binding{Name: "ASSETS", Type: "r2_bucket", BucketName: resourceName()},
		))
	})

	It("adopts the test zone, only once asked to, without changing it", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		zone := &cloudflarev1alpha1.Zone{
			ObjectMeta: metav1.ObjectMeta{
				Name: zoneKey.Name, Namespace: e2eNamespace,
				// Never delete the shared test zone: an adopted zone is kept
				// anyway, but the retain policy does not depend on that.
				Annotations: map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain},
			},
			Spec: cloudflarev1alpha1.ZoneSpec{
				AccountRef: corev1.LocalObjectReference{Name: accountKey.Name},
				ZoneSpecExtras: cloudflarev1alpha1.ZoneSpecExtras{
					Name: zoneName,
				},
			},
		}
		By("creating the Zone without an adoption policy, which leaves the existing zone alone")
		Expect(k8s.Create(ctx, zone)).To(Succeed())
		expectNotReady(zoneKey, zone, func() []metav1.Condition { return zone.Status.Conditions }, "AlreadyExists",
			gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)
		Expect(zone.Status.CloudflareMetadata.ZoneID).To(BeEmpty())

		By("setting the adopt policy")
		annotate(zone, map[string]string{reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt})
		expectReady(zoneKey, zone, func() []metav1.Condition { return zone.Status.Conditions })
		zoneID = zone.Status.CloudflareMetadata.ZoneID
		Expect(zoneID).NotTo(BeEmpty())
		Expect(zone.Annotations).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))

		By("recording the phases in which the zone has no entry point yet")
		newEntrypointPhases = phasesWithoutEntrypoint(ctx, cfAPI, zoneID)
	})

	It("creates a DNSRecord and leaves it alone once it is in sync", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		// ttl and proxied are left unset on purpose: Cloudflare reports them
		// anyway, and the controller must not keep "correcting" them.
		record := &cloudflarev1alpha1.DNSRecord{
			ObjectMeta: metav1.ObjectMeta{Name: recordKey.Name, Namespace: e2eNamespace},
			Spec: cloudflarev1alpha1.DNSRecordSpec{
				ZoneRef: cloudflarev1alpha1.ZoneReference{Name: zoneKey.Name},
				Name:    recordName(),
				Type:    "A",
				Content: "192.0.2.10",
				Comment: "kflare e2e " + run,
			},
		}
		Expect(k8s.Create(ctx, record)).To(Succeed())
		expectReady(recordKey, record, func() []metav1.Condition { return record.Status.Conditions })
		recordID = record.Status.CloudflareMetadata.RecordID

		cfRecord, err := cfAPI.record(ctx, zoneID, recordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfRecord.Content).To(Equal("192.0.2.10"))
		Expect(cfRecord.TTL).To(BeEquivalentTo(1))

		By("re-triggering the reconcile and checking Cloudflare is not written to again")
		modifiedOn := cfRecord.ModifiedOn
		patch := client.MergeFrom(record.DeepCopy())
		record.Annotations = map[string]string{"e2e.kflare.dev/touched": time.Now().Format(time.RFC3339)}
		Expect(k8s.Patch(ctx, record, patch)).To(Succeed())
		Consistently(func(g Gomega) {
			current, err := cfAPI.record(ctx, zoneID, recordID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(current.ModifiedOn).To(Equal(modifiedOn))
		}, 15*time.Second, 3*time.Second).Should(Succeed())
	})

	// pollRecord lists the zone's records with the DNSRecord's name every 250 ms
	// until the function it returns is called, which expects every poll to
	// have listed the one record, under its ID.
	pollRecord := func() func() {
		var polls, missing atomic.Int64
		stop, stopped := make(chan struct{}), make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(stopped)
			for {
				found, err := cfAPI.recordsNamed(ctx, zoneID, recordName())
				polls.Add(1)
				if err != nil || len(found) != 1 || found[0].ID != recordID {
					GinkgoWriter.Printf("rename: the zone listed %d records for %s (%v)\n", len(found), recordName(), err)
					missing.Add(1)
				}
				select {
				case <-stop:
					return
				case <-time.After(250 * time.Millisecond):
				}
			}
		}()
		return func() {
			GinkgoHelper()
			close(stop)
			<-stopped
			Expect(polls.Load()).To(BeNumerically(">", 1))
			Expect(missing.Load()).To(BeZero(), "the zone listed the record on every one of %d polls", polls.Load())
		}
	}

	It("keeps a DNS record, and its ID, through a rename of its DNSRecord", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		// A rename is a new resource with the old one's spec, and the old one's
		// deletion: a kustomize namePrefix, a Helm fullnameOverride.
		old := &cloudflarev1alpha1.DNSRecord{}
		Expect(k8s.Get(ctx, recordKey, old)).To(Succeed())
		renamedKey := client.ObjectKey{Namespace: e2eNamespace, Name: recordKey.Name + "-renamed"}
		renamed := &cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(renamedKey), Spec: old.Spec}
		Expect(k8s.Create(ctx, renamed)).To(Succeed())
		expectNotReady(renamedKey, renamed, func() []metav1.Condition { return renamed.Status.Conditions },
			"NameConflict", gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)

		// The zone must list the record, under its ID, on every poll through the
		// rename: deleting and creating it again would leave polls without it.
		expectListed := pollRecord()

		By("deleting the old DNSRecord, as a prune does")
		Expect(k8s.Delete(ctx, old)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, recordKey, &cloudflarev1alpha1.DNSRecord{}))
		}, e2eTimeout, e2ePoll).Should(BeTrue())
		expectReady(renamedKey, renamed, func() []metav1.Condition { return renamed.Status.Conditions })
		expectListed()
		Expect(renamed.Status.CloudflareMetadata.RecordID).To(Equal(recordID), "the record keeps its ID")
		Expect(renamed.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.DNSRecordIDLabel, recordID))
		Expect(renamed.Annotations).NotTo(HaveKey("kflare.dev/adopted"), "kflare created the record")
		// The specs that follow, and the deletion spec, know the DNSRecord by
		// its new name.
		recordKey = renamedKey
	})

	It("keeps a DNS record, and its ID, through a rename that deletes its DNSRecord first", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		// Argo CD prunes the old resource of a rename before it applies the new
		// one. The old DNSRecord keeps the record for the rename grace period, 30
		// seconds by default, and the new one's creation ends the wait.
		old := &cloudflarev1alpha1.DNSRecord{}
		Expect(k8s.Get(ctx, recordKey, old)).To(Succeed())
		renamedKey := client.ObjectKey{Namespace: e2eNamespace, Name: recordKey.Name + "-again"}
		renamed := &cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(renamedKey), Spec: old.Spec}
		expectListed := pollRecord()

		By("deleting the old DNSRecord, which keeps the record for the DNSRecord that replaces it")
		Expect(k8s.Delete(ctx, old)).To(Succeed())
		Consistently(func() error {
			return k8s.Get(ctx, recordKey, &cloudflarev1alpha1.DNSRecord{})
		}, 5*time.Second, time.Second).Should(Succeed(), "the old DNSRecord waits")

		By("creating the new DNSRecord, which the old one hands the record at once")
		Expect(k8s.Create(ctx, renamed)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, recordKey, &cloudflarev1alpha1.DNSRecord{}))
		}, 15*time.Second, time.Second).Should(BeTrue(), "well before the grace period is over")
		expectReady(renamedKey, renamed, func() []metav1.Condition { return renamed.Status.Conditions })
		expectListed()
		Expect(renamed.Status.CloudflareMetadata.RecordID).To(Equal(recordID), "the record keeps its ID")
		Expect(renamed.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.DNSRecordIDLabel, recordID))
		Expect(renamed.Annotations).NotTo(HaveKey("kflare.dev/adopted"), "kflare created the record")
		recordKey = renamedKey
	})

	It("observes a DNS record without changing it, and leaves it when the observing DNSRecord is deleted", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		// A second DNSRecord describes the record the first one manages, with
		// another comment, and only observes it.
		managed := &cloudflarev1alpha1.DNSRecord{}
		Expect(k8s.Get(ctx, recordKey, managed)).To(Succeed())
		before, err := cfAPI.record(ctx, zoneID, recordID)
		Expect(err).NotTo(HaveOccurred())

		observedKey := client.ObjectKey{Namespace: e2eNamespace, Name: "record-observed"}
		observed := &cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(observedKey), Spec: managed.Spec}
		observed.Annotations = map[string]string{"kflare.dev/management-policy": "observe"}
		observed.Spec.Comment = "kflare e2e observed " + run
		Expect(k8s.Create(ctx, observed)).To(Succeed())
		conditions := func() []metav1.Condition { return observed.Status.Conditions }
		expectNotReady(observedKey, observed, conditions, "DriftDetected", gitopshealth.ArgoCDDegraded,
			gitopshealth.FluxFailed)
		Expect(meta.FindStatusCondition(observed.Status.Conditions, cloudflarev1alpha1.ConditionReady).Message).To(
			ContainSubstring("differs from the spec in: comment."))
		Expect(observed.Status.CloudflareMetadata.RecordID).To(Equal(recordID))
		Expect(observed.Labels).NotTo(HaveKey(cloudflarev1alpha1.DNSRecordIDLabel), "an observed record is not claimed")

		By("reporting InSync once the manifest matches the record")
		patch := client.MergeFrom(observed.DeepCopy())
		observed.Spec.Comment = managed.Spec.Comment
		Expect(k8s.Patch(ctx, observed, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, observedKey, observed)).To(Succeed())
			ready := meta.FindStatusCondition(observed.Status.Conditions, cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil())
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue))
			g.Expect(ready.Reason).To(Equal("InSync"))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		By("deleting the observing DNSRecord, which leaves the record as it was")
		Expect(k8s.Delete(ctx, observed)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, observedKey, &cloudflarev1alpha1.DNSRecord{}))
		}, e2eTimeout, e2ePoll).Should(BeTrue())
		after, err := cfAPI.record(ctx, zoneID, recordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(after.ModifiedOn).To(Equal(before.ModifiedOn), "Cloudflare kept the record unchanged")
		Expect(after.Comment).To(Equal(before.Comment))
		Expect(k8s.Get(ctx, recordKey, managed)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(managed.Status.Conditions, cloudflarev1alpha1.ConditionReady)).To(BeTrue())
	})

	It("points a DNSRecord at the Tunnel, and follows the tunnel when it is recreated", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		hostname := func(id string) string { return id + ".cfargotunnel.com" }
		record := &cloudflarev1alpha1.DNSRecord{
			ObjectMeta: objectMeta(tunnelRecordKey),
			Spec: cloudflarev1alpha1.DNSRecordSpec{
				ZoneRef: cloudflarev1alpha1.ZoneReference{Name: zoneKey.Name},
				Name:    tunnelRecordName(),
				Type:    "CNAME",
				DNSRecordSpecExtras: cloudflarev1alpha1.DNSRecordSpecExtras{
					TunnelRef: &corev1.LocalObjectReference{Name: tunnelKey.Name},
				},
				Comment: "kflare e2e " + run,
			},
		}
		Expect(k8s.Create(ctx, record)).To(Succeed())
		expectReady(tunnelRecordKey, record, func() []metav1.Condition { return record.Status.Conditions })
		tunnelRecordID = record.Status.CloudflareMetadata.RecordID

		cfRecord, err := cfAPI.record(ctx, zoneID, tunnelRecordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfRecord.Type).To(BeEquivalentTo("CNAME"))
		Expect(cfRecord.Content).To(Equal(hostname(tunnelID)))
		Expect(cfRecord.Proxied).To(BeTrue())
		Expect(cfRecord.TTL).To(BeEquivalentTo(1))

		By("deleting the tunnel outside kflare, which the Tunnel recreates with a new ID")
		Expect(cfAPI.deleteTunnel(ctx, tunnelID)).To(Succeed())
		tunnel := &cloudflarev1alpha1.Tunnel{}
		Expect(k8s.Get(ctx, tunnelKey, tunnel)).To(Succeed())
		annotate(tunnel, map[string]string{"e2e.kflare.dev/touched": time.Now().Format(time.RFC3339Nano)})
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, tunnelKey, tunnel)).To(Succeed())
			g.Expect(tunnel.Status.CloudflareMetadata.TunnelID).NotTo(BeEmpty())
			g.Expect(tunnel.Status.CloudflareMetadata.TunnelID).NotTo(Equal(tunnelID))
		}, e2eTimeout, e2ePoll).Should(Succeed())
		tunnelID = tunnel.Status.CloudflareMetadata.TunnelID

		By("checking the record points at the new tunnel, still the same record, and the configuration follows too")
		Eventually(func(g Gomega) {
			current, err := cfAPI.record(ctx, zoneID, tunnelRecordID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(current.Content).To(Equal(hostname(tunnelID)))
			g.Expect(current.Proxied).To(BeTrue())
		}, e2eTimeout, e2ePoll).Should(Succeed())
		Eventually(func(g Gomega) {
			cfConfig, err := cfAPI.tunnelConfiguration(ctx, tunnelID)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(cfConfig.Config.Ingress).To(HaveLen(2))
		}, e2eTimeout, e2ePoll).Should(Succeed())
	})

	It("observes a tunnel and a DNS record that points at it, without changing either", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		// A second Tunnel and a second DNSRecord describe the tunnel and the
		// record the first ones manage, and only observe them. The record finds
		// its tunnel through the observed Tunnel.
		observe := map[string]string{"kflare.dev/management-policy": "observe"}
		recordBefore, err := cfAPI.record(ctx, zoneID, tunnelRecordID)
		Expect(err).NotTo(HaveOccurred())

		managedTunnel := &cloudflarev1alpha1.Tunnel{}
		Expect(k8s.Get(ctx, tunnelKey, managedTunnel)).To(Succeed())
		observedTunnelKey := client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-observed"}
		observedTunnel := &cloudflarev1alpha1.Tunnel{ObjectMeta: objectMeta(observedTunnelKey), Spec: managedTunnel.Spec}
		observedTunnel.Annotations = observe
		observedTunnel.Spec.CredentialsSecretRef.Name = "tunnel-observed-token"
		Expect(k8s.Create(ctx, observedTunnel)).To(Succeed())
		expectReady(observedTunnelKey, observedTunnel, func() []metav1.Condition { return observedTunnel.Status.Conditions })
		Expect(meta.FindStatusCondition(observedTunnel.Status.Conditions, cloudflarev1alpha1.ConditionReady).Reason).To(
			Equal("InSync"))
		Expect(observedTunnel.Status.CloudflareMetadata.TunnelID).To(Equal(tunnelID))
		Expect(observedTunnel.Labels).NotTo(HaveKey(cloudflarev1alpha1.TunnelIDLabel), "an observed tunnel is not claimed")

		managedRecord := &cloudflarev1alpha1.DNSRecord{}
		Expect(k8s.Get(ctx, tunnelRecordKey, managedRecord)).To(Succeed())
		observedRecordKey := client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-record-observed"}
		observedRecord := &cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(observedRecordKey), Spec: managedRecord.Spec}
		observedRecord.Annotations = observe
		observedRecord.Spec.TunnelRef = &corev1.LocalObjectReference{Name: observedTunnelKey.Name}
		Expect(k8s.Create(ctx, observedRecord)).To(Succeed())
		expectReady(observedRecordKey, observedRecord, func() []metav1.Condition { return observedRecord.Status.Conditions })
		Expect(meta.FindStatusCondition(observedRecord.Status.Conditions, cloudflarev1alpha1.ConditionReady).Reason).To(
			Equal("InSync"))
		Expect(observedRecord.Status.CloudflareMetadata.RecordID).To(Equal(tunnelRecordID))

		By("deleting both, which leaves the tunnel and the record as they were")
		for _, observed := range []client.Object{observedRecord, observedTunnel} {
			Expect(k8s.Delete(ctx, observed)).To(Succeed())
			Eventually(func() bool {
				return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKeyFromObject(observed), observed))
			}, e2eTimeout, e2ePoll).Should(BeTrue())
		}
		recordAfter, err := cfAPI.record(ctx, zoneID, tunnelRecordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(recordAfter.ModifiedOn).To(Equal(recordBefore.ModifiedOn), "Cloudflare kept the record unchanged")
		cfTunnel, err := cfAPI.tunnel(ctx, tunnelID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfTunnel.DeletedAt).To(BeZero(), "the tunnel is still there")
		Expect(apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Namespace: e2eNamespace, Name: "tunnel-observed-token"},
			&corev1.Secret{}))).To(BeTrue(), "an observed Tunnel writes no token Secret")
		Expect(k8s.Get(ctx, tunnelRecordKey, managedRecord)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(managedRecord.Status.Conditions, cloudflarev1alpha1.ConditionReady)).To(BeTrue())
		Expect(k8s.Get(ctx, tunnelKey, managedTunnel)).To(Succeed())
		Expect(meta.IsStatusConditionTrue(managedTunnel.Status.Conditions, cloudflarev1alpha1.ConditionReady)).To(BeTrue())
	})

	It("exposes a Service through a Tunnel with examples/expose-a-service", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		By("applying the example with this run's namespace, tunnel name, account and hostname")
		dir, err := utils.GetProjectDir()
		Expect(err).NotTo(HaveOccurred())
		raw, err := os.ReadFile(filepath.Join(dir, "examples", "expose-a-service", "expose-a-service.yaml"))
		Expect(err).NotTo(HaveOccurred())
		manifest := strings.NewReplacer(
			"hello.example.com", exampleHostname(),
			"example.com", zoneName,
			"kflare-example", exampleNamespace(),
			"name: my-account", "name: "+accountKey.Name,
		).Replace(string(raw))
		apply := exec.Command("kubectl", "apply", "-f", "-")
		apply.Stdin = strings.NewReader(manifest)
		_, err = utils.Run(apply)
		Expect(err).NotTo(HaveOccurred())
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: exampleNamespace()}}
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8s.Delete(ctx, namespace))).To(Succeed())
		})

		key := func(name string) client.ObjectKey { return client.ObjectKey{Namespace: exampleNamespace(), Name: name} }
		tunnel := &cloudflarev1alpha1.Tunnel{}
		expectReady(key("hello-tunnel"), tunnel, func() []metav1.Condition { return tunnel.Status.Conditions })
		routes := &cloudflarev1alpha1.TunnelConfiguration{}
		expectReady(key("hello-routes"), routes, func() []metav1.Condition { return routes.Status.Conditions })
		record := &cloudflarev1alpha1.DNSRecord{}
		expectReady(key("hello"), record, func() []metav1.Condition { return record.Status.Conditions })
		exampleTunnelID := tunnel.Status.CloudflareMetadata.TunnelID
		exampleRecordID := record.Status.CloudflareMetadata.RecordID
		cfRecord, err := cfAPI.record(ctx, zoneID, exampleRecordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfRecord.Content).To(Equal(exampleTunnelID + ".cfargotunnel.com"))
		Expect(cfRecord.Proxied).To(BeTrue())

		By("requesting https://" + exampleHostname() + " until cloudflared has connected the tunnel")
		zone, err := cfAPI.zone(ctx, zoneID)
		Expect(err).NotTo(HaveOccurred())
		Expect(zone.NameServers).NotTo(BeEmpty())
		httpClient := authoritativeClient(zone.NameServers[0])
		Eventually(func(g Gomega) {
			resp, err := httpClient.Get("https://" + exampleHostname())
			g.Expect(err).NotTo(HaveOccurred())
			defer func() { _ = resp.Body.Close() }()
			body, err := io.ReadAll(resp.Body)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(resp.StatusCode).To(Equal(http.StatusOK), string(body))
			// whoami answers with the request it received, which Cloudflare's
			// proxy added its headers to.
			g.Expect(string(body)).To(ContainSubstring("Hostname: whoami-"))
			g.Expect(string(body)).To(ContainSubstring("Cf-Connecting-Ip:"))
		}, 5*time.Minute, 5*time.Second).Should(Succeed())

		By("deleting the example's namespace, which deletes the record and the tunnel and keeps the adopted zone")
		Expect(k8s.Delete(ctx, namespace)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Name: exampleNamespace()}, &corev1.Namespace{}))
		}, 2*e2eTimeout, e2ePoll).Should(BeTrue(), "the example's namespace was not deleted")
		_, err = cfAPI.record(ctx, zoneID, exampleRecordID)
		Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "the example's record was not deleted: %v", err)
		cfTunnel, err := cfAPI.tunnel(ctx, exampleTunnelID)
		if err == nil {
			Expect(cfTunnel.DeletedAt).NotTo(BeZero(), "the example's tunnel was not deleted")
		} else {
			Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "unexpected error: %v", err)
		}
		_, err = cfAPI.zone(ctx, zoneID)
		Expect(err).NotTo(HaveOccurred(), "the adopted zone must still exist")
	})

	It("lets a DNSRecord in another namespace use the Zone, for the hostnames the Zone allows it", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		teamNamespace := resourceName() + "-team"
		allowedName := resourceName() + "-team." + zoneName
		refusedName := resourceName() + "-team-refused." + zoneName
		recordsNamed := func(name string) []dns.RecordResponse {
			records, err := cfAPI.recordsNamed(ctx, zoneID, name)
			Expect(err).NotTo(HaveOccurred())
			return records
		}
		// allow sets the Zone's spec.allowedReferences.
		allow := func(entries []cloudflarev1alpha1.ZoneAllowedReference) {
			zone := &cloudflarev1alpha1.Zone{}
			Expect(k8s.Get(ctx, zoneKey, zone)).To(Succeed())
			patch := client.MergeFrom(zone.DeepCopy())
			zone.Spec.AllowedReferences = entries
			Expect(k8s.Patch(ctx, zone, patch)).To(Succeed())
		}

		By("allowing the namespace one hostname of the zone")
		namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: teamNamespace}}
		Expect(k8s.Create(ctx, namespace)).To(Succeed())
		DeferCleanup(func() {
			Expect(client.IgnoreNotFound(k8s.Delete(ctx, namespace))).To(Succeed())
			allow(nil)
			for _, name := range []string{allowedName, refusedName} {
				for _, record := range recordsNamed(name) {
					_ = cfAPI.deleteRecord(ctx, zoneID, record.ID)
				}
			}
		})
		allow([]cloudflarev1alpha1.ZoneAllowedReference{{
			Namespaces: cloudflarev1alpha1.AllowedNamespaces{
				From: cloudflarev1alpha1.NamespacesFromSelector,
				Selector: &metav1.LabelSelector{
					MatchLabels: map[string]string{corev1.LabelMetadataName: teamNamespace},
				},
			},
			Hostnames: []string{allowedName},
		}})

		record := func(name, hostname string) *cloudflarev1alpha1.DNSRecord {
			return &cloudflarev1alpha1.DNSRecord{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: teamNamespace},
				Spec: cloudflarev1alpha1.DNSRecordSpec{
					ZoneRef: cloudflarev1alpha1.ZoneReference{Name: zoneKey.Name, Namespace: zoneKey.Namespace},
					Name:    hostname,
					Type:    "A",
					Content: "192.0.2.11",
					Comment: "kflare e2e " + run,
				},
			}
		}
		allowed := record("allowed", allowedName)
		Expect(k8s.Create(ctx, allowed)).To(Succeed())
		expectReady(client.ObjectKeyFromObject(allowed), allowed,
			func() []metav1.Condition { return allowed.Status.Conditions })
		Expect(allowed.Status.CloudflareMetadata.ZoneID).To(Equal(zoneID))
		cfRecord, err := cfAPI.record(ctx, zoneID, allowed.Status.CloudflareMetadata.RecordID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfRecord.Name).To(Equal(allowedName))
		Expect(cfRecord.Content).To(Equal("192.0.2.11"))

		By("refusing the namespace a hostname the Zone does not list, without a record in Cloudflare")
		refused := record("refused", refusedName)
		Expect(k8s.Create(ctx, refused)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, client.ObjectKeyFromObject(refused), refused)).To(Succeed())
			ready := meta.FindStatusCondition(refused.Status.Conditions, cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
			g.Expect(ready.Status).To(Equal(metav1.ConditionFalse))
			g.Expect(ready.Reason).To(Equal("ZoneReferenceNotAllowed"), ready.Message)
			expectGitOpsHealth(g, refused, gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)
		}, e2eTimeout, e2ePoll).Should(Succeed())
		Expect(recordsNamed(refusedName)).To(BeEmpty())

		By("deleting the namespace, which deletes its record from the zone")
		Expect(k8s.Delete(ctx, namespace)).To(Succeed())
		Eventually(func() bool {
			return apierrors.IsNotFound(k8s.Get(ctx, client.ObjectKey{Name: teamNamespace}, &corev1.Namespace{}))
		}, 2*e2eTimeout, e2ePoll).Should(BeTrue(), "the namespace was not deleted")
		Expect(recordsNamed(allowedName)).To(BeEmpty(), "the namespace's record was not deleted")
	})

	It("routes a pattern to the WorkerScript, excludes a sub-path and changes the exclusion in place", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		pattern := recordName() + "/*"
		route := &cloudflarev1alpha1.WorkerRoute{
			ObjectMeta: objectMeta(routeKey),
			Spec: cloudflarev1alpha1.WorkerRouteSpec{
				ZoneRef:         cloudflarev1alpha1.ZoneReference{Name: zoneKey.Name},
				Pattern:         pattern,
				WorkerScriptRef: &corev1.LocalObjectReference{Name: workerKey.Name},
			},
		}
		exclusion := &cloudflarev1alpha1.WorkerRoute{
			ObjectMeta: objectMeta(exclusionKey),
			Spec: cloudflarev1alpha1.WorkerRouteSpec{
				ZoneRef: cloudflarev1alpha1.ZoneReference{Name: zoneKey.Name},
				Pattern: recordName() + "/static/*",
			},
		}
		Expect(k8s.Create(ctx, route)).To(Succeed())
		Expect(k8s.Create(ctx, exclusion)).To(Succeed())
		expectReady(routeKey, route, func() []metav1.Condition { return route.Status.Conditions })
		expectReady(exclusionKey, exclusion, func() []metav1.Condition { return exclusion.Status.Conditions })
		routeID = route.Status.CloudflareMetadata.RouteID
		exclusionID = exclusion.Status.CloudflareMetadata.RouteID

		cfRoute, err := cfAPI.route(ctx, zoneID, routeID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfRoute.Pattern).To(Equal(pattern))
		Expect(cfRoute.Script).To(Equal(resourceName()))
		cfExclusion, err := cfAPI.route(ctx, zoneID, exclusionID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfExclusion.Script).To(BeEmpty())
		Expect(route.Status.CloudflareMetadata.ZoneID).To(Equal(zoneID))
		Expect(route.Status.CloudflareMetadata.Script).To(Equal(resourceName()))

		// setWorker points the exclusion at the WorkerScript, or at none, and
		// waits until Cloudflare's route says so, changed in place.
		setWorker := func(ref *corev1.LocalObjectReference, script string) {
			patch := client.MergeFrom(exclusion.DeepCopy())
			exclusion.Spec.WorkerScriptRef = ref
			Expect(k8s.Patch(ctx, exclusion, patch)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8s.Get(ctx, exclusionKey, exclusion)).To(Succeed())
				ready := meta.FindStatusCondition(exclusion.Status.Conditions, cloudflarev1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil())
				g.Expect(ready.ObservedGeneration).To(Equal(exclusion.Generation), "the change is not reconciled yet")
				g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s: %s", ready.Reason, ready.Message)
			}, e2eTimeout, e2ePoll).Should(Succeed())
			Expect(exclusion.Status.CloudflareMetadata.RouteID).To(Equal(exclusionID), "the route changed in place")
			Expect(exclusion.Status.CloudflareMetadata.Script).To(Equal(script))
			cfExclusion, err := cfAPI.route(ctx, zoneID, exclusionID)
			Expect(err).NotTo(HaveOccurred())
			Expect(cfExclusion.Script).To(Equal(script))
		}
		By("running the Worker for the sub-path")
		setWorker(&corev1.LocalObjectReference{Name: workerKey.Name}, resourceName())
		By("excluding the sub-path again")
		setWorker(nil, "")
	})

	It("adds a custom hostname, reports the records it waits for, changes its certificate and adopts it", func() {
		domain := os.Getenv("CF_E2E_CUSTOM_HOSTNAME_DOMAIN")
		if zoneName == "" || domain == "" {
			Skip("CF_E2E_ZONE and CF_E2E_CUSTOM_HOSTNAME_DOMAIN are not both set")
		}
		hostname := resourceName() + "." + domain
		// find lists the zone's custom hostnames with the run's hostname.
		find := func() []custom_hostnames.CustomHostnameListResponse {
			var params custom_hostnames.CustomHostnameListParams
			params.ZoneID.Value, params.ZoneID.Present = zoneID, true
			params.Hostname.Value.Exact.Value, params.Hostname.Value.Exact.Present = hostname, true
			params.Hostname.Present = true
			res, err := hostnames.List(ctx, params)
			Expect(err).NotTo(HaveOccurred())
			return res.Result
		}
		get := func(id string) (*custom_hostnames.CustomHostnameGetResponse, error) {
			var params custom_hostnames.CustomHostnameGetParams
			params.ZoneID.Value, params.ZoneID.Present = zoneID, true
			return hostnames.Get(ctx, id, params)
		}
		DeferCleanup(func() {
			for _, listed := range find() {
				var params custom_hostnames.CustomHostnameDeleteParams
				params.ZoneID.Value, params.ZoneID.Present = zoneID, true
				if _, err := hostnames.Delete(ctx, listed.ID, params); err != nil && !cfpkg.IsNotFound(err) {
					GinkgoWriter.Printf("cleanup: deleting custom hostname %s: %v\n", listed.ID, err)
				}
			}
		})
		newHostname := func() *cloudflarev1alpha1.CustomHostname {
			return &cloudflarev1alpha1.CustomHostname{
				ObjectMeta: objectMeta(customHostnameKey),
				Spec: cloudflarev1alpha1.CustomHostnameSpec{
					ZoneRef:  corev1.LocalObjectReference{Name: zoneKey.Name},
					Hostname: hostname,
				},
			}
		}
		conditions := func(obj *cloudflarev1alpha1.CustomHostname) func() []metav1.Condition {
			return func() []metav1.Condition { return obj.Status.Conditions }
		}

		ch := newHostname()
		Expect(k8s.Create(ctx, ch)).To(Succeed())
		expectNotReady(customHostnameKey, ch, conditions(ch), "PendingValidation", gitopshealth.ArgoCDProgressing,
			gitopshealth.FluxInProgress)
		id := ch.Status.CloudflareMetadata.CustomHostnameID
		Expect(id).NotTo(BeEmpty())
		Expect(ch.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.CustomHostnameIDLabel, id))
		Expect(ch.Spec.SSL.Method).To(Equal("txt"), "the CRD's default")
		Expect(ch.Status.CloudflareMetadata.HostnameStatus).To(Equal("pending"))
		Expect(ch.Status.CloudflareMetadata.OwnershipVerification).NotTo(BeNil())
		Expect(ch.Status.CloudflareMetadata.OwnershipVerification.Name).To(Equal("_cf-custom-hostname." + hostname))
		Expect(meta.FindStatusCondition(ch.Status.Conditions, cloudflarev1alpha1.ConditionReady).Message).To(
			ContainSubstring(ch.Status.CloudflareMetadata.OwnershipVerification.Value))
		cfHostname, err := get(id)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfHostname.Hostname).To(Equal(hostname))
		Expect(cfHostname.SSL.Method).To(Equal(custom_hostnames.DCVMethodTXT))
		Expect(cfHostname.SSL.Type).To(Equal(custom_hostnames.DomainValidationTypeDv))

		By("waiting for the certificate's validation records, which Cloudflare gives once it has started")
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, customHostnameKey, ch)).To(Succeed())
			g.Expect(ch.Status.CloudflareMetadata.SSLValidationRecords).NotTo(BeEmpty())
			g.Expect(ch.Status.CloudflareMetadata.SSLValidationRecords[0].TXTName).NotTo(BeEmpty())
		}, 12*time.Minute, e2ePoll).Should(Succeed())

		By("changing the certificate's minimum TLS version in place")
		patch := client.MergeFrom(ch.DeepCopy())
		ch.Spec.SSL.Settings = &cloudflarev1alpha1.CustomHostnameSSLSettings{MinTLSVersion: "1.2"}
		Expect(k8s.Patch(ctx, ch, patch)).To(Succeed())
		expectNotReady(customHostnameKey, ch, conditions(ch), "PendingValidation", gitopshealth.ArgoCDProgressing,
			gitopshealth.FluxInProgress)
		Expect(ch.Status.CloudflareMetadata.CustomHostnameID).To(Equal(id), "the custom hostname changed in place")
		cfHostname, err = get(id)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(cfHostname.SSL.Settings.MinTLSVersion)).To(Equal("1.2"))

		By("deleting it with the retain policy, which keeps the custom hostname")
		annotate(ch, map[string]string{reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyRetain})
		Expect(k8s.Delete(ctx, ch)).To(Succeed())
		expectGone(customHostnameKey, &cloudflarev1alpha1.CustomHostname{})
		_, err = get(id)
		Expect(err).NotTo(HaveOccurred(), "the retained custom hostname was deleted")

		By("adopting it with the adopt policy, found by its hostname, and the delete policy")
		ch = newHostname()
		ch.Spec.SSL.Settings = &cloudflarev1alpha1.CustomHostnameSSLSettings{MinTLSVersion: "1.2"}
		ch.Annotations = map[string]string{
			reconciler.AdoptionPolicyAnnotation: reconciler.AdoptionPolicyAdopt,
			reconciler.DeletionPolicyAnnotation: reconciler.DeletionPolicyDelete,
		}
		Expect(k8s.Create(ctx, ch)).To(Succeed())
		expectNotReady(customHostnameKey, ch, conditions(ch), "PendingValidation", gitopshealth.ArgoCDProgressing,
			gitopshealth.FluxInProgress)
		Expect(ch.Status.CloudflareMetadata.CustomHostnameID).To(Equal(id), "a new custom hostname was created")
		Expect(ch.Annotations).To(HaveKeyWithValue(reconciler.AdoptedAnnotation, "true"))

		By("deleting it, which deletes the custom hostname")
		Expect(k8s.Delete(ctx, ch)).To(Succeed())
		expectGone(customHostnameKey, &cloudflarev1alpha1.CustomHostname{})
		Eventually(func() bool {
			_, err := get(id)
			return cfpkg.IsNotFound(err)
		}, e2eTimeout, e2ePoll).Should(BeTrue(), "the custom hostname is still in Cloudflare")
		Expect(find()).To(BeEmpty())
	})

	It("writes WAF custom rules in priority order, updates a skip rule in place and leaves them alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		block := &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: objectMeta(wafKey),
			Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `starts_with(http.request.uri.path, "` + path + `")`,
					Description: "kflare e2e " + run,
					Priority:    10,
				},
				Action: "block",
			},
		}
		Expect(k8s.Create(ctx, block)).To(Succeed())
		expectReady(wafKey, block, func() []metav1.Condition { return block.Status.Conditions })
		Expect(block.Status.CloudflareMetadata.Ref).To(Equal(ruleRef("WAFCustomRule", wafKey)))

		By("adding a skip rule with a lower priority, which kflare places before the block rule")
		skip := &cloudflarev1alpha1.WAFCustomRule{
			ObjectMeta: objectMeta(wafSkipKey),
			Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:    corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression: `http.request.uri.path eq "` + path + `/health"`,
				},
				Action: "skip",
				// Listed out of order: the conversion sorts them, as Cloudflare
				// keeps the order it is sent.
				Ruleset:  "current",
				Phases:   []string{"http_request_sbfm", "http_ratelimit"},
				Products: []string{"waf", "bic"},
				Logging:  &cloudflarev1alpha1.WAFCustomRuleLogging{Enabled: false},
			},
		}
		Expect(k8s.Create(ctx, skip)).To(Succeed())
		expectReady(wafSkipKey, skip, func() []metav1.Condition { return skip.Status.Conditions })

		rules := phaseRules(ctx, cfAPI, zoneID, customRulesPhase)
		refs := make([]string, len(rules))
		for i, rule := range rules {
			refs[i] = rule.Ref
		}
		blockRef, skipRef := ruleRef("WAFCustomRule", wafKey), ruleRef("WAFCustomRule", wafSkipKey)
		Expect(slices.Index(refs, skipRef)).To(BeNumerically(">=", 0), "the skip rule is missing: %v", refs)
		Expect(slices.Index(refs, skipRef)).To(BeNumerically("<", slices.Index(refs, blockRef)))
		blockRule := rules[slices.Index(refs, blockRef)]
		Expect(blockRule.ID).To(Equal(block.Status.CloudflareMetadata.RuleID))
		Expect(blockRule.Action).To(Equal("block"))
		Expect(blockRule.Expression).To(Equal(block.Spec.Expression))
		Expect(blockRule.Description).To(Equal(block.Spec.Description))
		skipRule := rules[slices.Index(refs, skipRef)]
		Expect(skipRule.ID).To(Equal(skip.Status.CloudflareMetadata.RuleID))
		Expect(skipRule.Logging).To(MatchJSON(`{"enabled":false}`))
		Expect(rawActionParameters(ctx, cfAPI, zoneID, customRulesPhase, skipRef)).To(MatchJSON(
			`{"ruleset":"current","phases":["http_ratelimit","http_request_sbfm"],"products":["bic","waf"]}`))

		expectIdle(ctx, k8s, cfAPI, zoneID, customRulesPhase, block)

		By("skipping the rest of the phase instead, with logging left to Cloudflare, which updates the rule in place")
		patch := client.MergeFrom(skip.DeepCopy())
		skip.Spec.Ruleset, skip.Spec.Phases, skip.Spec.Logging = "", nil, nil
		skip.Spec.Phase, skip.Spec.Products = "current", []string{"securityLevel"}
		Expect(k8s.Patch(ctx, skip, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, customRulesPhase), skipRef)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", skipRef)
			g.Expect(updated.ID).To(Equal(skipRule.ID))
			// Cloudflare logs a skip rule's matches unless told otherwise.
			g.Expect(updated.Logging).To(MatchJSON(`{"enabled":true}`))
			g.Expect(rawActionParameters(ctx, cfAPI, zoneID, customRulesPhase, skipRef)).To(MatchJSON(
				`{"phase":"current","products":["securityLevel"]}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		// Cloudflare must store the phase as sent, and kflare count the logging
		// it fills in as unset, or the rule would be rewritten on every reconcile.
		expectIdle(ctx, k8s, cfAPI, zoneID, customRulesPhase, skip)
	})

	It("writes a rate limiting rule, updates it in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		rule := &cloudflarev1alpha1.RateLimitRule{
			ObjectMeta: objectMeta(rateLimitKey),
			Spec: cloudflarev1alpha1.RateLimitRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `starts_with(http.request.uri.path, "/` + resourceName() + `")`,
					Description: "kflare e2e " + run,
				},
				Action: "block",
				// Listed out of order: the conversion sorts them, as Cloudflare
				// keeps the order it is sent.
				Ratelimit: &cloudflarev1alpha1.RateLimitRuleRatelimit{
					Characteristics: []string{"ip.src", "cf.colo.id"}, Period: 10, RequestsPerPeriod: new(int64(50)),
					MitigationTimeout: new(int64(10)), RequestsToOrigin: new(true),
				},
				Response: &cloudflarev1alpha1.RateLimitRuleResponse{
					StatusCode: 429, ContentType: "application/json", Content: `{"error":"rate limited"}`,
				},
			},
		}
		Expect(k8s.Create(ctx, rule)).To(Succeed())
		expectReady(rateLimitKey, rule, func() []metav1.Condition { return rule.Status.Conditions })
		ref := ruleRef("RateLimitRule", rateLimitKey)
		Expect(rule.Status.CloudflareMetadata.Ref).To(Equal(ref))

		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, rateLimitPhase), ref)
		Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
		Expect(cfRule.ID).To(Equal(rule.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("block"))
		Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
		Expect(cfRule.Description).To(Equal(rule.Spec.Description))
		Expect(cfRule.Ratelimit).To(MatchJSON(`{"characteristics":["cf.colo.id","ip.src"],"period":10,
			"requests_per_period":50,"mitigation_timeout":10,"requests_to_origin":true}`))
		Expect(jsonAt(cfRule.ActionParameters, "response")).To(MatchJSON(
			`{"status_code":429,"content_type":"application/json","content":"{\"error\":\"rate limited\"}"}`))

		By("raising the limit and counting cached requests too, which updates the rule in place")
		patch := client.MergeFrom(rule.DeepCopy())
		rule.Spec.Ratelimit.RequestsPerPeriod = new(int64(100))
		rule.Spec.Ratelimit.RequestsToOrigin = new(false)
		Expect(k8s.Patch(ctx, rule, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, rateLimitPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(updated.Ratelimit).To(MatchJSON(`{"characteristics":["cf.colo.id","ip.src"],"period":10,
				"requests_per_period":100,"mitigation_timeout":10}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		// Cloudflare stores requests_to_origin false as absent: a rule that
		// sent it would differ from the stored one on every reconcile.
		expectIdle(ctx, k8s, cfAPI, zoneID, rateLimitPhase, rule)
	})

	It("writes a transform rule of each type to its phase, updates one in place and then leaves them alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		transformRule := func(key client.ObjectKey, typ string) *cloudflarev1alpha1.TransformRule {
			return &cloudflarev1alpha1.TransformRule{
				ObjectMeta: objectMeta(key),
				Spec: cloudflarev1alpha1.TransformRuleSpec{
					RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
						ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
						Expression:  `starts_with(http.request.uri.path, "` + path + `")`,
						Description: "kflare e2e " + run,
					},
					Type: typ,
				},
			}
		}
		urlRewrite := transformRule(urlRewriteKey, "urlRewrite")
		urlRewrite.Spec.URI = &cloudflarev1alpha1.TransformRuleURI{
			Path:  &cloudflarev1alpha1.TransformRuleURIPath{Value: path + "/rewritten"},
			Query: &cloudflarev1alpha1.TransformRuleURIQuery{Value: new("")},
		}
		requestHeaders := transformRule(requestHeadersKey, "requestHeaders")
		requestHeaders.Spec.Headers = []cloudflarev1alpha1.TransformRuleHeader{
			{Name: "x-kflare-e2e", Operation: "set", Expression: "ip.src.country"},
			{Name: "x-kflare-e2e-removed", Operation: "remove"},
		}
		responseHeaders := transformRule(responseHeadersKey, "responseHeaders")
		responseHeaders.Spec.Headers = []cloudflarev1alpha1.TransformRuleHeader{
			{Name: "x-kflare-e2e", Operation: "add", Value: run},
			{Name: "x-frame-options", Operation: "set", Value: "DENY"},
		}
		for _, rule := range []*cloudflarev1alpha1.TransformRule{urlRewrite, requestHeaders, responseHeaders} {
			Expect(k8s.Create(ctx, rule)).To(Succeed())
		}
		phases := map[string]string{"urlRewrite": urlRewritePhase, "requestHeaders": requestHeadersPhase,
			"responseHeaders": responseHeadersPhase}
		cfRules := map[string]storedRule{}
		for _, rule := range []*cloudflarev1alpha1.TransformRule{urlRewrite, requestHeaders, responseHeaders} {
			key := client.ObjectKeyFromObject(rule)
			expectReady(key, rule, func() []metav1.Condition { return rule.Status.Conditions })
			ref := ruleRef("TransformRule", key)
			Expect(rule.Status.CloudflareMetadata.Ref).To(Equal(ref))
			cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, phases[rule.Spec.Type]), ref)
			Expect(ok).To(BeTrue(), "the %s phase has no rule with ref %s", phases[rule.Spec.Type], ref)
			Expect(cfRule.ID).To(Equal(rule.Status.CloudflareMetadata.RuleID))
			Expect(cfRule.Action).To(Equal("rewrite"))
			Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
			Expect(cfRule.Description).To(Equal(rule.Spec.Description))
			Expect(cfRule.ActionParameters).NotTo(BeNil())
			cfRules[rule.Spec.Type] = cfRule
		}
		Expect(jsonAt(cfRules["urlRewrite"].ActionParameters, "uri")).To(MatchJSON(
			`{"path":{"value":"` + path + `/rewritten"},"query":{"value":""}}`))
		Expect(jsonAt(cfRules["requestHeaders"].ActionParameters, "headers")).To(MatchJSON(`{
			"x-kflare-e2e":{"operation":"set","expression":"ip.src.country"},
			"x-kflare-e2e-removed":{"operation":"remove"}}`))
		Expect(jsonAt(cfRules["responseHeaders"].ActionParameters, "headers")).To(MatchJSON(`{
			"x-kflare-e2e":{"operation":"add","value":"` + run + `"},
			"x-frame-options":{"operation":"set","value":"DENY"}}`))

		By("changing a response header's value, which updates the rule in place")
		patch := client.MergeFrom(responseHeaders.DeepCopy())
		responseHeaders.Spec.Headers[0].Value = run + "-changed"
		Expect(k8s.Patch(ctx, responseHeaders, patch)).To(Succeed())
		ref := ruleRef("TransformRule", responseHeadersKey)
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, responseHeadersPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRules["responseHeaders"].ID))
			g.Expect(jsonAt(updated.ActionParameters, "headers", "x-kflare-e2e", "value")).To(
				MatchJSON(`"` + run + `-changed"`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		for _, rule := range []*cloudflarev1alpha1.TransformRule{urlRewrite, requestHeaders, responseHeaders} {
			expectIdle(ctx, k8s, cfAPI, zoneID, phases[rule.Spec.Type], rule)
		}
	})

	It("writes a single redirect, updates it in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		redirect := &cloudflarev1alpha1.RedirectRule{
			ObjectMeta: objectMeta(redirectKey),
			Spec: cloudflarev1alpha1.RedirectRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `http.request.uri.path eq "` + path + `"`,
					Description: "kflare e2e " + run,
				},
				FromValue: cloudflarev1alpha1.RedirectRuleFromValue{
					TargetURL: cloudflarev1alpha1.RedirectRuleFromValueTargetURL{
						Expression: `concat("https://", http.host, "` + path + `/redirected")`,
					},
					StatusCode:          new(int64(302)),
					PreserveQueryString: new(true),
				},
			},
		}
		Expect(k8s.Create(ctx, redirect)).To(Succeed())
		expectReady(redirectKey, redirect, func() []metav1.Condition { return redirect.Status.Conditions })
		ref := ruleRef("RedirectRule", redirectKey)
		Expect(redirect.Status.CloudflareMetadata.Ref).To(Equal(ref))
		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, redirectPhase), ref)
		Expect(ok).To(BeTrue(), "the %s phase has no rule with ref %s", redirectPhase, ref)
		Expect(cfRule.ID).To(Equal(redirect.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("redirect"))
		Expect(cfRule.Expression).To(Equal(redirect.Spec.Expression))
		Expect(cfRule.Description).To(Equal(redirect.Spec.Description))
		Expect(cfRule.ActionParameters).NotTo(BeNil())
		target := redirect.Spec.FromValue.TargetURL.Expression
		Expect(jsonAt(cfRule.ActionParameters, "from_value")).To(MatchJSON(`{"status_code":302,
			"target_url":{"expression":` + strconv.Quote(target) + `},"preserve_query_string":true}`))

		By("switching to a static URL and a permanent redirect, which updates the rule in place")
		moved := "https://" + zoneName + path + "/moved"
		patch := client.MergeFrom(redirect.DeepCopy())
		redirect.Spec.FromValue.TargetURL = cloudflarev1alpha1.RedirectRuleFromValueTargetURL{Value: moved}
		redirect.Spec.FromValue.StatusCode = new(int64(308))
		Expect(k8s.Patch(ctx, redirect, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, redirectPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(jsonAt(updated.ActionParameters, "from_value")).To(MatchJSON(`{"status_code":308,
				"target_url":{"value":"` + moved + `"},"preserve_query_string":true}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		expectIdle(ctx, k8s, cfAPI, zoneID, redirectPhase, redirect)
	})

	It("writes a cache rule, updates it in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		rule := &cloudflarev1alpha1.CacheRule{
			ObjectMeta: objectMeta(cacheKey),
			Spec: cloudflarev1alpha1.CacheRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `starts_with(http.request.uri.path, "` + path + `/")`,
					Description: "kflare e2e " + run,
				},
				Cache: new(true),
				EdgeTTL: &cloudflarev1alpha1.CacheRuleEdgeTTL{
					Mode: "override_origin", Default: new(int64(86400)),
					StatusCodeTTL: []cloudflarev1alpha1.CacheRuleEdgeTTLStatusCodeTTL{
						{StatusCode: new(int64(404)), Value: 60},
						{StatusCodeRange: &cloudflarev1alpha1.CacheRuleEdgeTTLStatusCodeTTLStatusCodeRange{
							From: new(int64(500)),
						}},
					},
				},
				BrowserTTL: &cloudflarev1alpha1.CacheRuleBrowserTTL{Mode: "override_origin", Default: new(int64(3600))},
				CacheKey: &cloudflarev1alpha1.CacheRuleCacheKey{
					CustomKey: &cloudflarev1alpha1.CacheRuleCacheKeyCustomKey{
						QueryString: &cloudflarev1alpha1.CacheRuleCacheKeyCustomKeyQueryString{
							Exclude: &cloudflarev1alpha1.CacheRuleCacheKeyCustomKeyQueryStringExclude{All: true},
						},
					},
				},
				Vary: &cloudflarev1alpha1.CacheRuleVary{
					Default: &cloudflarev1alpha1.CacheRuleVaryDefault{Action: "passthrough"},
					Headers: []cloudflarev1alpha1.CacheRuleVaryHeader{
						{Name: "accept", Action: "normalize", MediaTypes: []string{"image/avif", "image/webp"}},
					},
				},
			},
		}
		Expect(k8s.Create(ctx, rule)).To(Succeed())
		expectReady(cacheKey, rule, func() []metav1.Condition { return rule.Status.Conditions })
		ref := ruleRef("CacheRule", cacheKey)
		Expect(rule.Status.CloudflareMetadata.Ref).To(Equal(ref))
		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, cachePhase), ref)
		Expect(ok).To(BeTrue(), "the %s phase has no rule with ref %s", cachePhase, ref)
		Expect(cfRule.ID).To(Equal(rule.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("set_cache_settings"))
		Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
		Expect(cfRule.Description).To(Equal(rule.Spec.Description))
		const settings = `"cache": true,
			"cache_key": {"custom_key": {"query_string": {"exclude": {"all": true}}}},
			"vary": {"default": {"action": "passthrough"},
				"headers": {"accept": {"action": "normalize", "media_types": ["image/avif", "image/webp"]}}}`
		const statusCodes = `"status_code_ttl": [{"status_code": 404, "value": 60},
			{"status_code_range": {"from": 500}, "value": 0}]`
		Expect(rawActionParameters(ctx, cfAPI, zoneID, cachePhase, ref)).To(MatchJSON(`{` + settings + `,
			"edge_ttl": {"mode": "override_origin", "default": 86400, ` + statusCodes + `},
			"browser_ttl": {"mode": "override_origin", "default": 3600}}`))

		By("respecting the origin's browser TTL and caching for two hours at the edge, which updates the rule in place")
		patch := client.MergeFrom(rule.DeepCopy())
		rule.Spec.BrowserTTL = &cloudflarev1alpha1.CacheRuleBrowserTTL{Mode: "respect_origin"}
		rule.Spec.EdgeTTL.Default = new(int64(7200))
		Expect(k8s.Patch(ctx, rule, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, cachePhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(rawActionParameters(ctx, cfAPI, zoneID, cachePhase, ref)).To(MatchJSON(`{` + settings + `,
				"edge_ttl": {"mode": "override_origin", "default": 7200, ` + statusCodes + `},
				"browser_ttl": {"mode": "respect_origin"}}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		expectIdle(ctx, k8s, cfAPI, zoneID, cachePhase, rule)
	})

	It("writes a configuration rule, updates it in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		rule := &cloudflarev1alpha1.ConfigurationRule{
			ObjectMeta: objectMeta(configurationKey),
			Spec: cloudflarev1alpha1.ConfigurationRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `starts_with(http.request.uri.path, "` + path + `/")`,
					Description: "kflare e2e " + run,
				},
				SecurityLevel: "high",
				SSL:           "strict",
				RocketLoader:  new(false),
				DisableZaraz:  new(true),
				Polish:        "off",
				WebmcpPacks:   []string{"mcp-server-client", "c2pa"},
			},
		}
		Expect(k8s.Create(ctx, rule)).To(Succeed())
		expectReady(configurationKey, rule, func() []metav1.Condition { return rule.Status.Conditions })
		ref := ruleRef("ConfigurationRule", configurationKey)
		Expect(rule.Status.CloudflareMetadata.Ref).To(Equal(ref))
		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, configurationPhase), ref)
		Expect(ok).To(BeTrue(), "the %s phase has no rule with ref %s", configurationPhase, ref)
		Expect(cfRule.ID).To(Equal(rule.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("set_config"))
		Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
		Expect(cfRule.Description).To(Equal(rule.Spec.Description))
		// The packs are a set, which kflare sorts.
		Expect(rawActionParameters(ctx, cfAPI, zoneID, configurationPhase, ref)).To(MatchJSON(`{
			"security_level": "high", "ssl": "strict", "rocket_loader": false, "disable_zaraz": true, "polish": "off",
			"webmcp_packs": ["c2pa", "mcp-server-client"]}`))

		By("lowering the security level, loading scripts asynchronously and dropping the packs, in place")
		patch := client.MergeFrom(rule.DeepCopy())
		rule.Spec.SecurityLevel = "medium"
		rule.Spec.RocketLoader = new(true)
		rule.Spec.WebmcpPacks = nil
		Expect(k8s.Patch(ctx, rule, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, configurationPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(rawActionParameters(ctx, cfAPI, zoneID, configurationPhase, ref)).To(MatchJSON(`{
				"security_level": "medium", "ssl": "strict", "rocket_loader": true, "disable_zaraz": true,
				"polish": "off"}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		expectIdle(ctx, k8s, cfAPI, zoneID, configurationPhase, rule)
	})

	It("writes an origin rule, updates it in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		path := "/" + resourceName()
		rule := &cloudflarev1alpha1.OriginRule{
			ObjectMeta: objectMeta(originKey),
			Spec: cloudflarev1alpha1.OriginRuleSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  `starts_with(http.request.uri.path, "` + path + `/")`,
					Description: "kflare e2e " + run,
				},
				Origin: cloudflarev1alpha1.OriginRuleOrigin{Port: 8443},
			},
		}
		Expect(k8s.Create(ctx, rule)).To(Succeed())
		expectReady(originKey, rule, func() []metav1.Condition { return rule.Status.Conditions })
		ref := ruleRef("OriginRule", originKey)
		Expect(rule.Status.CloudflareMetadata.Ref).To(Equal(ref))
		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, originPhase), ref)
		Expect(ok).To(BeTrue(), "the %s phase has no rule with ref %s", originPhase, ref)
		Expect(cfRule.ID).To(Equal(rule.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("route"))
		Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
		Expect(cfRule.Description).To(Equal(rule.Spec.Description))
		Expect(rawActionParameters(ctx, cfAPI, zoneID, originPhase, ref)).To(MatchJSON(`{"origin": {"port": 8443}}`))

		By("moving the requests to port 8080, in place")
		patch := client.MergeFrom(rule.DeepCopy())
		rule.Spec.Origin.Port = 8080
		Expect(k8s.Patch(ctx, rule, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, originPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(rawActionParameters(ctx, cfAPI, zoneID, originPhase, ref)).To(
				MatchJSON(`{"origin": {"port": 8080}}`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		expectIdle(ctx, k8s, cfAPI, zoneID, originPhase, rule)
	})

	It("turns managed transforms on, and changes them in place without touching those it no longer lists", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		Expect(enabledTransforms(ctx, transforms, zoneID)).To(BeEmpty(),
			"the zone's managed transforms must all be off: the run turns them all off at the end")
		transformsTurnedOn = true
		transform := &cloudflarev1alpha1.ManagedTransform{
			ObjectMeta: objectMeta(managedTransformKey),
			Spec: cloudflarev1alpha1.ManagedTransformSpec{
				SettingsSpec: cloudflarev1alpha1.SettingsSpec{ZoneRef: corev1.LocalObjectReference{Name: zoneKey.Name}},
				ManagedRequestHeaders: []cloudflarev1alpha1.ManagedTransformManagedRequestHeader{
					{ID: "add_visitor_location_headers", Enabled: true},
				},
				ManagedResponseHeaders: []cloudflarev1alpha1.ManagedTransformManagedResponseHeader{
					{ID: "remove_x-powered-by_header", Enabled: true},
				},
			},
		}
		Expect(k8s.Create(ctx, transform)).To(Succeed())
		expectReady(managedTransformKey, transform, func() []metav1.Condition { return transform.Status.Conditions })
		Expect(transform.Status.CloudflareMetadata.ZoneID).To(Equal(zoneID))
		Expect(enabledTransforms(ctx, transforms, zoneID)).To(
			ConsistOf("add_visitor_location_headers", "remove_x-powered-by_header"))

		By("turning one off and another on, in place, and no longer listing the third")
		patch := client.MergeFrom(transform.DeepCopy())
		transform.Spec.ManagedRequestHeaders[0].Enabled = false
		transform.Spec.ManagedResponseHeaders = []cloudflarev1alpha1.ManagedTransformManagedResponseHeader{
			{ID: "add_security_headers", Enabled: true},
		}
		Expect(k8s.Patch(ctx, transform, patch)).To(Succeed())
		Eventually(func() []string {
			return enabledTransforms(ctx, transforms, zoneID)
		}, e2eTimeout, e2ePoll).Should(ConsistOf("remove_x-powered-by_header", "add_security_headers"))
	})

	It("configures zone settings, and changes them in place", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		Expect(cfAPI.zoneSettings(ctx, zoneID)).To(Equal(e2eZoneSettings),
			"nobody may have configured the zone settings the spec writes: the run writes them back at the end")
		zoneSettingsWritten = true
		settings := &cloudflarev1alpha1.ZoneSettings{
			ObjectMeta: objectMeta(zoneSettingsKey),
			Spec: cloudflarev1alpha1.ZoneSettingsSpec{
				SettingsSpec:   cloudflarev1alpha1.SettingsSpec{ZoneRef: corev1.LocalObjectReference{Name: zoneKey.Name}},
				AlwaysUseHTTPS: "on",
				MinTLSVersion:  "1.2",
			},
		}
		Expect(k8s.Create(ctx, settings)).To(Succeed())
		expectReady(zoneSettingsKey, settings, func() []metav1.Condition { return settings.Status.Conditions })
		Expect(settings.Status.CloudflareMetadata.ZoneID).To(Equal(zoneID))
		Expect(cfAPI.zoneSettings(ctx, zoneID)).To(Equal(map[string]string{
			"always_use_https": `"on"`, "min_tls_version": `"1.2"`, "security_level": `"medium"`,
		}))

		By("lowering the minimum TLS version and raising the security level, in place")
		patch := client.MergeFrom(settings.DeepCopy())
		settings.Spec.MinTLSVersion = "1.1"
		settings.Spec.SecurityLevel = "high"
		Expect(k8s.Patch(ctx, settings, patch)).To(Succeed())
		Eventually(func() map[string]string {
			return cfAPI.zoneSettings(ctx, zoneID)
		}, e2eTimeout, e2ePoll).Should(Equal(map[string]string{
			"always_use_https": `"on"`, "min_tls_version": `"1.1"`, "security_level": `"high"`,
		}))
	})

	It("deploys the Free Managed Ruleset, updates its overrides in place and then leaves it alone", func() {
		if zoneName == "" {
			Skip("CF_E2E_ZONE is not set")
		}
		deployment := &cloudflarev1alpha1.ManagedRuleset{
			ObjectMeta: objectMeta(managedKey),
			Spec: cloudflarev1alpha1.ManagedRulesetSpec{
				RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
					ZoneRef:     corev1.LocalObjectReference{Name: zoneKey.Name},
					Expression:  "true",
					Description: "kflare e2e " + run,
				},
				ID: freeManagedRulesetID,
				Overrides: &cloudflarev1alpha1.ManagedRulesetOverrides{
					Categories: []cloudflarev1alpha1.ManagedRulesetOverridesCategory{
						{Category: "wordpress", Action: "log"},
						{Category: "log4j", Action: "managed_challenge"},
					},
				},
			},
		}
		Expect(k8s.Create(ctx, deployment)).To(Succeed())
		expectReady(managedKey, deployment, func() []metav1.Condition { return deployment.Status.Conditions })
		ref := ruleRef("ManagedRuleset", managedKey)
		Expect(deployment.Status.CloudflareMetadata.Ref).To(Equal(ref))

		cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, managedPhase), ref)
		Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
		Expect(cfRule.ID).To(Equal(deployment.Status.CloudflareMetadata.RuleID))
		Expect(cfRule.Action).To(Equal("execute"))
		Expect(cfRule.Expression).To(Equal("true"))
		Expect(cfRule.Description).To(Equal(deployment.Spec.Description))
		Expect(cfRule.ActionParameters).NotTo(BeNil())
		Expect(jsonAt(cfRule.ActionParameters, "id")).To(MatchJSON(`"` + freeManagedRulesetID + `"`))
		Expect(jsonAt(cfRule.ActionParameters, "version")).To(MatchJSON(`"latest"`))
		// Cloudflare keeps the overrides in the order they are sent, the
		// spec's.
		Expect(jsonAt(cfRule.ActionParameters, "overrides")).To(MatchJSON(`{"categories":[
			{"category":"wordpress","action":"log"},{"category":"log4j","action":"managed_challenge"}]}`))

		By("turning a rule off, which updates the deployment in place")
		patch := client.MergeFrom(deployment.DeepCopy())
		deployment.Spec.Overrides.Rules = []cloudflarev1alpha1.ManagedRulesetOverridesRule{
			{ID: "9f7e454e4cad45abbcc40696037f70df", Enabled: new(false)}, // Shellshock
		}
		Expect(k8s.Patch(ctx, deployment, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			updated, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, managedPhase), ref)
			g.Expect(ok).To(BeTrue(), "Cloudflare has no rule with ref %s", ref)
			g.Expect(updated.ID).To(Equal(cfRule.ID))
			g.Expect(jsonAt(updated.ActionParameters, "overrides", "rules")).To(MatchJSON(
				`[{"id":"9f7e454e4cad45abbcc40696037f70df","enabled":false}]`))
		}, e2eTimeout, e2ePoll).Should(Succeed())

		expectIdle(ctx, k8s, cfAPI, zoneID, managedPhase, deployment)
	})

	It("manages an IP list, and writes a rule that uses it once the list exists", func() {
		var rule *cloudflarev1alpha1.WAFCustomRule
		if zoneName != "" {
			By("creating a WAF custom rule that uses the list, which Cloudflare refuses while the list does not exist")
			rule = &cloudflarev1alpha1.WAFCustomRule{
				ObjectMeta: objectMeta(listRuleKey),
				Spec: cloudflarev1alpha1.WAFCustomRuleSpec{
					RulesetRuleSpec: cloudflarev1alpha1.RulesetRuleSpec{
						ZoneRef: corev1.LocalObjectReference{Name: zoneKey.Name},
						Expression: `ip.src in $` + listName() +
							` and starts_with(http.request.uri.path, "/` + resourceName() + `/office")`,
						Description: "kflare e2e " + run,
					},
					Action: "block",
				},
			}
			Expect(k8s.Create(ctx, rule)).To(Succeed())
			Eventually(func(g Gomega) {
				g.Expect(k8s.Get(ctx, listRuleKey, rule)).To(Succeed())
				ready := meta.FindStatusCondition(rule.Status.Conditions, cloudflarev1alpha1.ConditionReady)
				g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
				g.Expect(ready.Reason).To(Equal("TerminalError"))
				g.Expect(ready.Message).To(ContainSubstring("is unknown"))
				expectGitOpsHealth(g, rule, gitopshealth.ArgoCDDegraded, gitopshealth.FluxFailed)
			}, e2eTimeout, e2ePoll).Should(Succeed())
		}

		list := &cloudflarev1alpha1.IPList{
			ObjectMeta: objectMeta(listKey),
			Spec: cloudflarev1alpha1.IPListSpec{
				AccountRef:  corev1.LocalObjectReference{Name: accountKey.Name},
				Name:        listName(),
				Description: "kflare e2e " + run,
				IPListSpecExtras: cloudflarev1alpha1.IPListSpecExtras{Items: []cloudflarev1alpha1.IPListItem{
					{IP: "192.0.2.1", Comment: "documentation address"},
					{IP: "198.51.100.0/24"},
					{IP: "2001:DB8::/48"},
				}},
			},
		}
		Expect(k8s.Create(ctx, list)).To(Succeed())
		expectReady(listKey, list, func() []metav1.Condition { return list.Status.Conditions })
		listID = list.Status.CloudflareMetadata.ListID
		Expect(list.Labels).To(HaveKeyWithValue(cloudflarev1alpha1.IPListIDLabel, listID))
		Expect(list.Status.CloudflareMetadata.NumItems).To(BeEquivalentTo(3))
		cfList, err := cfAPI.list(ctx, listID)
		Expect(err).NotTo(HaveOccurred())
		Expect(cfList.Name).To(Equal(listName()))
		Expect(cfList.Kind).To(Equal(rules.ListGetResponseKindIP))
		Expect(cfList.Description).To(Equal(list.Spec.Description))
		Expect(listItems(ctx, cfAPI, listID)).To(
			ConsistOf("192.0.2.1 documentation address", "198.51.100.0/24", "2001:db8::/48"))

		if rule != nil {
			By("writing the rule once the list exists")
			expectReady(listRuleKey, rule, func() []metav1.Condition { return rule.Status.Conditions })
			cfRule, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, customRulesPhase), ruleRef("WAFCustomRule", listRuleKey))
			Expect(ok).To(BeTrue(), "the rule that uses the list was not written")
			Expect(cfRule.Expression).To(Equal(rule.Spec.Expression))
		}

		By("changing the items, which Cloudflare replaces in the same list")
		patch := client.MergeFrom(list.DeepCopy())
		list.Spec.Items = []cloudflarev1alpha1.IPListItem{
			{IP: "192.0.2.1", Comment: "front door"},
			{IP: "203.0.113.7/32"},
		}
		Expect(k8s.Patch(ctx, list, patch)).To(Succeed())
		Eventually(func(g Gomega) {
			g.Expect(k8s.Get(ctx, listKey, list)).To(Succeed())
			ready := meta.FindStatusCondition(list.Status.Conditions, cloudflarev1alpha1.ConditionReady)
			g.Expect(ready).NotTo(BeNil(), "no Ready condition yet")
			g.Expect(ready.ObservedGeneration).To(Equal(list.Generation))
			g.Expect(ready.Status).To(Equal(metav1.ConditionTrue), "%s: %s", ready.Reason, ready.Message)
		}, e2eTimeout, e2ePoll).Should(Succeed())
		Expect(list.Status.CloudflareMetadata.ListID).To(Equal(listID))
		Expect(listItems(ctx, cfAPI, listID)).To(ConsistOf("192.0.2.1 front door", "203.0.113.7"))

		By("re-triggering the reconcile and checking the list is not written to again")
		modified := func() string {
			current, err := cfAPI.list(ctx, listID)
			Expect(err).NotTo(HaveOccurred())
			return current.ModifiedOn
		}
		before := modified()
		patch = client.MergeFrom(list.DeepCopy())
		list.Annotations = map[string]string{"e2e.kflare.dev/touched": time.Now().Format(time.RFC3339)}
		Expect(k8s.Patch(ctx, list, patch)).To(Succeed())
		Consistently(modified, 15*time.Second, 3*time.Second).Should(Equal(before))
	})

	It("removes everything from Cloudflare when everything is deleted at once", func() {

		// One delete for everything, in no particular order, like `kubectl delete
		// -f` on a directory: parents must wait for the children that need them
		// (Zone, Tunnel, KVNamespace, R2Bucket, D1Database, CloudflareAccount and its token Secret;
		// the Tunnel also waits for the DNSRecord that points at it), and Cloudflare deletes the
		// IP list only once the rule using it is gone.
		By("deleting every resource at once")
		everything := []client.Object{
			&cloudflarev1alpha1.WorkerRoute{ObjectMeta: objectMeta(routeKey)},
			&cloudflarev1alpha1.WorkerRoute{ObjectMeta: objectMeta(exclusionKey)},
			&cloudflarev1alpha1.WAFCustomRule{ObjectMeta: objectMeta(wafKey)},
			&cloudflarev1alpha1.WAFCustomRule{ObjectMeta: objectMeta(wafSkipKey)},
			&cloudflarev1alpha1.RateLimitRule{ObjectMeta: objectMeta(rateLimitKey)},
			&cloudflarev1alpha1.ManagedRuleset{ObjectMeta: objectMeta(managedKey)},
			&cloudflarev1alpha1.TransformRule{ObjectMeta: objectMeta(urlRewriteKey)},
			&cloudflarev1alpha1.TransformRule{ObjectMeta: objectMeta(requestHeadersKey)},
			&cloudflarev1alpha1.TransformRule{ObjectMeta: objectMeta(responseHeadersKey)},
			&cloudflarev1alpha1.RedirectRule{ObjectMeta: objectMeta(redirectKey)},
			&cloudflarev1alpha1.CacheRule{ObjectMeta: objectMeta(cacheKey)},
			&cloudflarev1alpha1.ConfigurationRule{ObjectMeta: objectMeta(configurationKey)},
			&cloudflarev1alpha1.OriginRule{ObjectMeta: objectMeta(originKey)},
			&cloudflarev1alpha1.ManagedTransform{ObjectMeta: objectMeta(managedTransformKey)},
			&cloudflarev1alpha1.ZoneSettings{ObjectMeta: objectMeta(zoneSettingsKey)},
			&cloudflarev1alpha1.WAFCustomRule{ObjectMeta: objectMeta(listRuleKey)},
			&cloudflarev1alpha1.IPList{ObjectMeta: objectMeta(listKey)},
			&cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(recordKey)},
			&cloudflarev1alpha1.DNSRecord{ObjectMeta: objectMeta(tunnelRecordKey)},
			&cloudflarev1alpha1.TunnelConfiguration{ObjectMeta: objectMeta(tunnelConfigKey)},
			&cloudflarev1alpha1.WorkerScript{ObjectMeta: objectMeta(workerKey)},
			&cloudflarev1alpha1.KVNamespace{ObjectMeta: objectMeta(kvKey)},
			&cloudflarev1alpha1.R2Bucket{ObjectMeta: objectMeta(bucketKey)},
			&cloudflarev1alpha1.R2Bucket{ObjectMeta: objectMeta(euBucketKey)},
			&cloudflarev1alpha1.D1Database{ObjectMeta: objectMeta(d1Key)},
			&cloudflarev1alpha1.Tunnel{ObjectMeta: objectMeta(tunnelKey)},
			&cloudflarev1alpha1.Zone{ObjectMeta: objectMeta(zoneKey)},
			&cloudflarev1alpha1.CloudflareAccount{ObjectMeta: objectMeta(accountKey)},
			&corev1.Secret{ObjectMeta: objectMeta(client.ObjectKey{Namespace: e2eNamespace, Name: "cloudflare-token"})},
			&corev1.Secret{ObjectMeta: objectMeta(client.ObjectKey{Namespace: e2eNamespace, Name: workerSecretName})},
		}
		for _, obj := range everything {
			Expect(client.IgnoreNotFound(k8s.Delete(ctx, obj))).To(Succeed())
		}
		for _, obj := range everything {
			expectGone(client.ObjectKeyFromObject(obj), obj)
		}

		By("checking Cloudflare")
		cfTunnel, err := cfAPI.tunnel(ctx, tunnelID)
		if err == nil {
			Expect(cfTunnel.DeletedAt).NotTo(BeZero(), "tunnel was not deleted")
		} else {
			Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "unexpected error: %v", err)
		}
		Expect(workerNames(ctx, cfAPI)).NotTo(ContainElement(resourceName()))
		Expect(kvNamespaces(ctx, cfAPI)).NotTo(HaveKey(kvNamespaceID))
		// R2 is off: uncomment once it is paid for again.
		// for _, jurisdiction := range []r2.BucketGetParamsCfR2Jurisdiction{
		// 	r2.BucketGetParamsCfR2JurisdictionDefault, r2.BucketGetParamsCfR2JurisdictionEu,
		// } {
		// 	_, err = getBucket(jurisdiction)
		// 	Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "the %s bucket was not deleted: %v", jurisdiction, err)
		// }
		Expect(d1DatabaseIDs(ctx, cfAPI, resourceName())).To(BeEmpty(), "the D1 database was not deleted")
		if listID != "" {
			_, err = cfAPI.list(ctx, listID)
			Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "IP list was not deleted: %v", err)
		}
		if zoneName != "" {
			for _, id := range []string{recordID, tunnelRecordID} {
				_, err := cfAPI.record(ctx, zoneID, id)
				Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "record %s was not deleted: %v", id, err)
			}
			for _, id := range routeIDs(routeID, exclusionID) {
				_, err = cfAPI.route(ctx, zoneID, id)
				Expect(cfpkg.IsNotFound(err)).To(BeTrue(), "route %s was not deleted: %v", id, err)
			}
			for _, rule := range phaseRules(ctx, cfAPI, zoneID, customRulesPhase) {
				Expect(rule.Ref).NotTo(BeElementOf(ruleRef("WAFCustomRule", wafKey), ruleRef("WAFCustomRule", wafSkipKey),
					ruleRef("WAFCustomRule", listRuleKey)), "rule %s was not deleted", rule.ID)
			}
			_, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, rateLimitPhase), ruleRef("RateLimitRule", rateLimitKey))
			Expect(ok).To(BeFalse(), "the rate limiting rule was not deleted")
			for phase, key := range map[string]client.ObjectKey{urlRewritePhase: urlRewriteKey,
				requestHeadersPhase: requestHeadersKey, responseHeadersPhase: responseHeadersKey} {
				_, ok := ruleByRef(phaseRules(ctx, cfAPI, zoneID, phase), ruleRef("TransformRule", key))
				Expect(ok).To(BeFalse(), "the transform rule in %s was not deleted", phase)
			}
			_, ok = ruleByRef(phaseRules(ctx, cfAPI, zoneID, redirectPhase), ruleRef("RedirectRule", redirectKey))
			Expect(ok).To(BeFalse(), "the redirect rule was not deleted")
			_, ok = ruleByRef(phaseRules(ctx, cfAPI, zoneID, cachePhase), ruleRef("CacheRule", cacheKey))
			Expect(ok).To(BeFalse(), "the cache rule was not deleted")
			_, ok = ruleByRef(phaseRules(ctx, cfAPI, zoneID, configurationPhase),
				ruleRef("ConfigurationRule", configurationKey))
			Expect(ok).To(BeFalse(), "the configuration rule was not deleted")
			_, ok = ruleByRef(phaseRules(ctx, cfAPI, zoneID, originPhase), ruleRef("OriginRule", originKey))
			Expect(ok).To(BeFalse(), "the origin rule was not deleted")
			Expect(enabledTransforms(ctx, transforms, zoneID)).To(BeEmpty(), "the managed transforms were not turned off")
			Expect(cfAPI.zoneSettings(ctx, zoneID)).To(Equal(e2eZoneSettings), "the zone settings were not reset")
			_, err = cfAPI.entrypoint(ctx, zoneID, managedPhase)
			Expect(cfpkg.IsNotFound(err)).To(BeTrue(),
				"the managed phase's emptied entry point was not deleted, which leaves Cloudflare's default off: %v", err)
			_, err = cfAPI.zone(ctx, zoneID)
			Expect(err).NotTo(HaveOccurred(), "the retained zone must still exist")
		}
	})
})

// kvNamespaces maps the account's KV namespace IDs to their titles.
func kvNamespaces(ctx context.Context, api *cloudflareAPI) map[string]string {
	namespaces, err := listKVNamespaces(ctx, api)
	Expect(err).NotTo(HaveOccurred())
	return namespaces
}

// listKVNamespaces maps the account's KV namespace IDs to their titles, for a
// cleanup that reports an error and goes on.
func listKVNamespaces(ctx context.Context, api *cloudflareAPI) (map[string]string, error) {
	var params kv.NamespaceListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	out := map[string]string{}
	pages := api.kvNamespaces.ListAutoPaging(ctx, params)
	for pages.Next() {
		out[pages.Current().ID] = pages.Current().Title
	}
	return out, pages.Err()
}

// d1DatabaseIDs returns the IDs of the account's D1 databases named name.
func d1DatabaseIDs(ctx context.Context, api *cloudflareAPI, name string) []string {
	ids, err := d1DatabasesNamed(ctx, api, name)
	Expect(err).NotTo(HaveOccurred())
	return ids
}

// d1DatabasesNamed lists the IDs of the account's D1 databases named name.
func d1DatabasesNamed(ctx context.Context, api *cloudflareAPI, name string) ([]string, error) {
	var params d1.DatabaseListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	params.Name.Value, params.Name.Present = name, true
	var ids []string
	pages := api.databases.ListAutoPaging(ctx, params)
	for pages.Next() {
		// The name filter matches part of a name: compare it in full.
		if db := pages.Current(); db.Name == name {
			ids = append(ids, db.UUID)
		}
	}
	return ids, pages.Err()
}

// workerNames lists the Worker script names in the account.
func workerNames(ctx context.Context, api *cloudflareAPI) []string {
	var params workers.ScriptListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	var names []string
	pages := api.scripts.ListAutoPaging(ctx, params)
	for pages.Next() {
		names = append(names, pages.Current().ID)
	}
	Expect(pages.Err()).NotTo(HaveOccurred())
	return names
}

// cleanupCloudflare deletes the tunnel, Worker, DNS records and Worker routes
// this run may have created. It only reports problems: it runs after the specs, whether
// or not they passed.
func cleanupCloudflare(
	ctx context.Context,
	api *cloudflareAPI,
	name, zoneID string,
	records, routes []string,
) {
	report := func(what string, err error) {
		if err != nil && !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: %s: %v\n", what, err)
		}
	}

	cleanupTunnel(ctx, api, name)

	var params workers.ScriptDeleteParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	_, err := api.scripts.Delete(ctx, name, params)
	report("deleting Worker", err)

	if zoneID != "" {
		for _, record := range records {
			found, err := api.recordsNamed(ctx, zoneID, record)
			report("listing DNS records", err)
			for _, r := range found {
				report("deleting DNS record "+r.ID, api.deleteRecord(ctx, zoneID, r.ID))
			}
		}
		for _, id := range routes {
			report("deleting Worker route "+id, api.deleteRoute(ctx, zoneID, id))
		}
	}
}

// cleanupTunnel deletes the account's tunnels named name, disconnecting any
// connector first. It only reports problems, like cleanupCloudflare.
func cleanupTunnel(ctx context.Context, api *cloudflareAPI, name string) {
	var params zero_trust.TunnelCloudflaredListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	params.Name.Value, params.Name.Present = name, true
	params.IsDeleted.Value, params.IsDeleted.Present = false, true
	var ids []string
	pages := api.tunnels.ListAutoPaging(ctx, params)
	for pages.Next() {
		ids = append(ids, pages.Current().ID)
	}
	if err := pages.Err(); err != nil {
		GinkgoWriter.Printf("cleanup: listing tunnels named %s: %v\n", name, err)
		return
	}
	for _, id := range ids {
		var connections zero_trust.TunnelCloudflaredConnectionDeleteParams
		connections.AccountID.Value, connections.AccountID.Present = api.accountID, true
		if _, err := api.connections.Delete(ctx, id, connections); err != nil && !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: removing the connections of tunnel %s: %v\n", id, err)
		}
		var tunnel zero_trust.TunnelCloudflaredDeleteParams
		tunnel.AccountID.Value, tunnel.AccountID.Present = api.accountID, true
		if _, err := api.tunnels.Delete(ctx, id, tunnel); err != nil && !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: deleting tunnel %s: %v\n", id, err)
		}
	}
}

// authoritativeClient returns an HTTP client that resolves hostnames through
// nameserver, one of a zone's authoritative name servers, instead of the
// system's resolver. A resolver that asked for a new hostname a moment before
// Cloudflare served it would cache the miss for the zone's negative TTL, half
// an hour.
func authoritativeClient(nameserver string) *http.Client {
	resolver := &net.Resolver{
		PreferGo: true,
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, net.JoinHostPort(nameserver, "53"))
		},
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Resolver: resolver}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.DialContext = dialer.DialContext
	return &http.Client{Timeout: 20 * time.Second, Transport: transport}
}

// objectMeta names the object at key.
func objectMeta(key client.ObjectKey) metav1.ObjectMeta {
	return metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}
}

// routeIDs returns the non-empty route IDs among ids.
func routeIDs(ids ...string) []string {
	var out []string
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	return out
}

// ruleRef is the ref of the rule the resource of kind at key manages:
// "kflare-" and the first 32 hex characters of the SHA-256 of
// kind/namespace/name, as ARCHITECTURE.md documents it. It is computed here
// independently, to check the controller keeps to it.
func ruleRef(kind string, key client.ObjectKey) string {
	sum := sha256.Sum256([]byte(kind + "/" + key.Namespace + "/" + key.Name))
	return "kflare-" + hex.EncodeToString(sum[:16])
}

// ruleByRef returns the rule with ref among rules.
func ruleByRef(rules []storedRule, ref string) (storedRule, bool) {
	i := slices.IndexFunc(rules, func(rule storedRule) bool { return rule.Ref == ref })
	if i < 0 {
		return storedRule{}, false
	}
	return rules[i], true
}

// phaseRules returns the zone's rules in phase, in order, or none when the
// zone has no entry point in the phase.
func phaseRules(ctx context.Context, api *cloudflareAPI, zoneID, phase string) []storedRule {
	entrypoint, err := api.entrypoint(ctx, zoneID, phase)
	if cfpkg.IsNotFound(err) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred())
	var ruleset struct {
		Rules []storedRule `json:"rules"`
	}
	Expect(json.Unmarshal([]byte(entrypoint.JSON.RawJSON()), &ruleset)).To(Succeed())
	return ruleset.Rules
}

// rawActionParameters returns the action parameters of the rule with ref in
// the zone's entry point for phase, as the JSON Cloudflare returns.
func rawActionParameters(ctx context.Context, api *cloudflareAPI, zoneID, phase, ref string) string {
	rule, ok := ruleByRef(phaseRules(ctx, api, zoneID, phase), ref)
	if !ok {
		Fail("the " + phase + " phase has no rule with ref " + ref)
	}
	return string(rule.ActionParameters)
}

// phaseVersion returns the version of the zone's entry point in phase, which
// Cloudflare bumps on every write.
func phaseVersion(ctx context.Context, api *cloudflareAPI, zoneID, phase string) string {
	entrypoint, err := api.entrypoint(ctx, zoneID, phase)
	Expect(err).NotTo(HaveOccurred())
	Expect(entrypoint.Version).NotTo(BeEmpty())
	return entrypoint.Version
}

// expectIdle re-triggers the reconcile of rule, a resource whose rule is in
// sync, and checks that its phase's entry point is not written to again.
func expectIdle(ctx context.Context, k8s client.Client, api *cloudflareAPI, zoneID, phase string, rule client.Object) {
	By("re-triggering the reconcile and checking the ruleset is not written to again")
	version := phaseVersion(ctx, api, zoneID, phase)
	patch := client.MergeFrom(rule.DeepCopyObject().(client.Object))
	rule.SetAnnotations(map[string]string{"e2e.kflare.dev/touched": time.Now().Format(time.RFC3339)})
	Expect(k8s.Patch(ctx, rule, patch)).To(Succeed())
	Consistently(func() string {
		return phaseVersion(ctx, api, zoneID, phase)
	}, 15*time.Second, 3*time.Second).Should(Equal(version))
}

// listItems returns the items of the account's list with listID, as "ip
// comment" strings.
func listItems(ctx context.Context, api *cloudflareAPI, listID string) []string {
	var params rules.ListItemListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	params.PerPage.Value, params.PerPage.Present = 500, true
	var out []string
	pages := api.listItems.ListAutoPaging(ctx, listID, params)
	for pages.Next() {
		item := pages.Current()
		Expect(item.IP).NotTo(BeEmpty(), "item %s is not an address", item.ID)
		out = append(out, strings.TrimSpace(item.IP+" "+item.Comment))
	}
	Expect(pages.Err()).NotTo(HaveOccurred())
	return out
}

// cleanupList deletes the account's list named name, if there is one. It
// only reports problems: it runs after the specs, whether or not they passed.
// verifyToken asks Cloudflare for token's status and expiry (RFC 3339, empty
// when it never expires) with plain HTTP, rather than through kflare's
// client, whose answer the spec checks: the endpoint of accountID's
// account-owned tokens, then the user one.
func verifyToken(ctx context.Context, token, accountID string) (status, expiresOn string) {
	GinkgoHelper()
	for _, path := range []string{"accounts/" + accountID + "/tokens/verify", "user/tokens/verify"} {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet,
			"https://api.cloudflare.com/client/v4/"+path, nil)
		Expect(err).NotTo(HaveOccurred())
		req.Header.Set("Authorization", "Bearer "+token)
		res, err := http.DefaultClient.Do(req)
		Expect(err).NotTo(HaveOccurred())
		var body struct {
			Result struct {
				Status    string `json:"status"`
				ExpiresOn string `json:"expires_on"`
			} `json:"result"`
		}
		err = json.NewDecoder(res.Body).Decode(&body)
		_ = res.Body.Close()
		if res.StatusCode == http.StatusOK {
			Expect(err).NotTo(HaveOccurred())
			return body.Result.Status, body.Result.ExpiresOn
		}
	}
	Fail("Cloudflare verified the token on neither endpoint")
	return "", ""
}

func cleanupList(ctx context.Context, api *cloudflareAPI, name string) {
	var params rules.ListListParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	var ids []string
	pages := api.lists.ListAutoPaging(ctx, params)
	for pages.Next() {
		if pages.Current().Name == name {
			ids = append(ids, pages.Current().ID)
		}
	}
	if err := pages.Err(); err != nil {
		GinkgoWriter.Printf("cleanup: listing IP lists: %v\n", err)
		return
	}
	for _, id := range ids {
		var params rules.ListDeleteParams
		params.AccountID.Value, params.AccountID.Present = api.accountID, true
		if _, err := api.lists.Delete(ctx, id, params); err != nil {
			GinkgoWriter.Printf("cleanup: deleting IP list %s: %v\n", id, err)
		}
	}
}

// cleanupD1Database deletes the account's D1 databases named name. It only
// reports problems: it runs after the specs, whether or not they passed.
func cleanupD1Database(ctx context.Context, api *cloudflareAPI, name string) {
	ids, err := d1DatabasesNamed(ctx, api, name)
	if err != nil {
		GinkgoWriter.Printf("cleanup: listing D1 databases: %v\n", err)
		return
	}
	for _, id := range ids {
		var params d1.DatabaseDeleteParams
		params.AccountID.Value, params.AccountID.Present = api.accountID, true
		if _, err := api.databases.Delete(ctx, id, params); err != nil && !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: deleting D1 database %s: %v\n", id, err)
		}
	}
}

// phasesWithoutEntrypoint returns those of keptEntrypointPhases in which the
// zone has no entry point. A run calls it before it writes its first rule, and
// deletes afterwards only the entry points of the phases it returned, so that
// one someone made on purpose stays.
func phasesWithoutEntrypoint(ctx context.Context, api *cloudflareAPI, zoneID string) []string {
	var phases []string
	for _, phase := range keptEntrypointPhases {
		_, err := api.entrypoint(ctx, zoneID, phase)
		if cfpkg.IsNotFound(err) {
			phases = append(phases, phase)
			continue
		}
		Expect(err).NotTo(HaveOccurred(), "reading the %s entry point", phase)
	}
	return phases
}

// cleanupEmptyEntrypoint deletes the zone's entry point in phase if it holds
// no rules, so a rule the run did not write keeps its entry point. It only
// reports problems: it runs after the specs, whether or not
// they passed.
func cleanupEmptyEntrypoint(ctx context.Context, api *cloudflareAPI, zoneID, phase string) {
	ruleset, err := api.entrypoint(ctx, zoneID, phase)
	if err != nil {
		if !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: reading the %s entry point: %v\n", phase, err)
		}
		return
	}
	if len(ruleset.Rules) > 0 {
		return
	}
	var params rulesets.RulesetDeleteParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	if err := api.rulesets.Delete(ctx, ruleset.ID, params); err != nil && !cfpkg.IsNotFound(err) {
		GinkgoWriter.Printf("cleanup: deleting the empty %s entry point: %v\n", phase, err)
	}
}

// cleanupRules deletes the rules with refs from the zone's entry point in
// phase.
func cleanupRules(
	ctx context.Context, api *cloudflareAPI, ruleService *rulesets.RuleService, zoneID, phase string, refs ...string,
) {
	ruleset, err := api.entrypoint(ctx, zoneID, phase)
	if err != nil {
		if !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: reading the %s rules: %v\n", phase, err)
		}
		return
	}
	for _, rule := range ruleset.Rules {
		if !slices.Contains(refs, rule.Ref) {
			continue
		}
		var params rulesets.RuleDeleteParams
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		if _, err := ruleService.Delete(ctx, ruleset.ID, rule.ID, params); err != nil && !cfpkg.IsNotFound(err) {
			GinkgoWriter.Printf("cleanup: deleting %s rule %s: %v\n", phase, rule.ID, err)
		}
	}
}

// enabledTransforms returns the IDs of the zone's managed transforms that are
// on, request and response transforms alike.
func enabledTransforms(
	ctx context.Context, transforms *managed_transforms.ManagedTransformService, zoneID string,
) []string {
	var params managed_transforms.ManagedTransformListParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	listed, err := transforms.List(ctx, params)
	Expect(err).NotTo(HaveOccurred())
	// Since cloudflare-go v7.14.0 the response is a union of one struct, which
	// types the lists.
	settings, ok := listed.AsUnion().(managed_transforms.ManagedTransformListResponseObject)
	Expect(ok).To(BeTrue(), "the managed transforms read as %T", listed.AsUnion())
	var ids []string
	for _, transform := range settings.ManagedRequestHeaders {
		if transform.Enabled {
			ids = append(ids, transform.ID)
		}
	}
	for _, transform := range settings.ManagedResponseHeaders {
		if transform.Enabled {
			ids = append(ids, transform.ID)
		}
	}
	return ids
}

// cleanupManagedTransforms turns all of the zone's managed transforms off, as
// the run found them, with the reset kflare calls. It only reports problems: it
// runs after the specs, whether or not they passed.
func cleanupManagedTransforms(
	ctx context.Context, transforms *managed_transforms.ManagedTransformService, zoneID string,
) {
	var params managed_transforms.ManagedTransformDeleteParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	if err := transforms.Delete(ctx, params); err != nil {
		GinkgoWriter.Printf("cleanup: turning the managed transforms off: %v\n", err)
	}
}
