/*
Copyright 2026 Jonathan Graniero.

SPDX-License-Identifier: MIT
*/

package e2e

import (
	"context"
	"encoding/json"

	"github.com/cloudflare/cloudflare-go/v7/d1"
	"github.com/cloudflare/cloudflare-go/v7/dns"
	"github.com/cloudflare/cloudflare-go/v7/kv"
	"github.com/cloudflare/cloudflare-go/v7/rules"
	"github.com/cloudflare/cloudflare-go/v7/rulesets"
	"github.com/cloudflare/cloudflare-go/v7/shared"
	"github.com/cloudflare/cloudflare-go/v7/workers"
	"github.com/cloudflare/cloudflare-go/v7/zero_trust"
	"github.com/cloudflare/cloudflare-go/v7/zones"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	cfpkg "github.com/JonathanGraniero/kflare/pkg/cloudflare"
)

// cloudflareAPI reads and cleans up Cloudflare's side of a run, through the cloudflare-go v7 services kflare calls,
// built as kflare builds them.
type cloudflareAPI struct {
	accountID      string
	records        *dns.RecordService
	routes         *workers.RouteService
	scripts        *workers.ScriptService
	scriptSettings *workers.ScriptScriptAndVersionSettingService
	kvNamespaces   *kv.NamespaceService
	databases      *d1.DatabaseService
	tunnels        *zero_trust.TunnelCloudflaredService
	connections    *zero_trust.TunnelCloudflaredConnectionService
	configurations *zero_trust.TunnelCloudflaredConfigurationService
	lists          *rules.ListService
	listItems      *rules.ListItemService
	phases         *rulesets.PhaseService
	rulesets       *rulesets.RulesetService
	zones          *zones.ZoneService
	settings       *zones.SettingService
}

func newCloudflareAPI(token, accountID string) *cloudflareAPI {
	GinkgoHelper()
	client, err := cfpkg.New(token)
	Expect(err).NotTo(HaveOccurred())
	opts := client.V7Options()
	return &cloudflareAPI{
		accountID:      accountID,
		records:        dns.NewRecordService(opts...),
		routes:         workers.NewRouteService(opts...),
		scripts:        workers.NewScriptService(opts...),
		scriptSettings: workers.NewScriptScriptAndVersionSettingService(opts...),
		kvNamespaces:   kv.NewNamespaceService(opts...),
		databases:      d1.NewDatabaseService(opts...),
		tunnels:        zero_trust.NewTunnelCloudflaredService(opts...),
		connections:    zero_trust.NewTunnelCloudflaredConnectionService(opts...),
		configurations: zero_trust.NewTunnelCloudflaredConfigurationService(opts...),
		lists:          rules.NewListService(opts...),
		listItems:      rules.NewListItemService(opts...),
		phases:         rulesets.NewPhaseService(opts...),
		rulesets:       rulesets.NewRulesetService(opts...),
		zones:          zones.NewZoneService(opts...),
		settings:       zones.NewSettingService(opts...),
	}
}

func (api *cloudflareAPI) record(ctx context.Context, zoneID, id string) (*dns.RecordResponse, error) {
	var params dns.RecordGetParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	return api.records.Get(ctx, id, params)
}

// recordsNamed returns the zone's DNS records named name exactly.
func (api *cloudflareAPI) recordsNamed(ctx context.Context, zoneID, name string) ([]dns.RecordResponse, error) {
	var params dns.RecordListParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	params.Name.Value.Exact.Value, params.Name.Value.Exact.Present = name, true
	params.Name.Present = true
	var out []dns.RecordResponse
	pages := api.records.ListAutoPaging(ctx, params)
	for pages.Next() {
		out = append(out, pages.Current())
	}
	return out, pages.Err()
}

func (api *cloudflareAPI) deleteRecord(ctx context.Context, zoneID, id string) error {
	var params dns.RecordDeleteParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	_, err := api.records.Delete(ctx, id, params)
	return err
}

func (api *cloudflareAPI) route(ctx context.Context, zoneID, id string) (*workers.RouteGetResponse, error) {
	var params workers.RouteGetParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	return api.routes.Get(ctx, id, params)
}

func (api *cloudflareAPI) deleteRoute(ctx context.Context, zoneID, id string) error {
	var params workers.RouteDeleteParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	_, err := api.routes.Delete(ctx, id, params)
	return err
}

func (api *cloudflareAPI) tunnel(ctx context.Context, id string) (*shared.CloudflareTunnel, error) {
	var params zero_trust.TunnelCloudflaredGetParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	return api.tunnels.Get(ctx, id, params)
}

func (api *cloudflareAPI) deleteTunnel(ctx context.Context, id string) error {
	var params zero_trust.TunnelCloudflaredDeleteParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	_, err := api.tunnels.Delete(ctx, id, params)
	return err
}

func (api *cloudflareAPI) tunnelConfiguration(
	ctx context.Context, tunnelID string,
) (*zero_trust.TunnelCloudflaredConfigurationGetResponse, error) {
	var params zero_trust.TunnelCloudflaredConfigurationGetParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	return api.configurations.Get(ctx, tunnelID, params)
}

func (api *cloudflareAPI) list(ctx context.Context, id string) (*rules.ListGetResponse, error) {
	var params rules.ListGetParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	return api.lists.Get(ctx, id, params)
}

func (api *cloudflareAPI) deleteKVNamespace(ctx context.Context, id string) error {
	var params kv.NamespaceDeleteParams
	params.AccountID.Value, params.AccountID.Present = api.accountID, true
	_, err := api.kvNamespaces.Delete(ctx, id, params)
	return err
}

// entrypoint returns the zone's entry point ruleset in phase.
func (api *cloudflareAPI) entrypoint(ctx context.Context, zoneID, phase string) (*rulesets.PhaseGetResponse, error) {
	var params rulesets.PhaseGetParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	return api.phases.Get(ctx, rulesets.Phase(phase), params)
}

func (api *cloudflareAPI) zone(ctx context.Context, zoneID string) (*zones.Zone, error) {
	var params zones.ZoneGetParams
	params.ZoneID.Value, params.ZoneID.Present = zoneID, true
	return api.zones.Get(ctx, params)
}

// storedRule is a ruleset rule as Cloudflare returns it. cloudflare-go v7 types a rule as a union of its actions, so
// the specs read it from its JSON, and compare its parameters as JSON: Cloudflare stores them as kflare sends them.
type storedRule struct {
	ID               string          `json:"id"`
	Ref              string          `json:"ref"`
	Action           string          `json:"action"`
	Expression       string          `json:"expression"`
	Description      string          `json:"description"`
	Logging          json.RawMessage `json:"logging"`
	Ratelimit        json.RawMessage `json:"ratelimit"`
	ActionParameters json.RawMessage `json:"action_parameters"`
}

// jsonAt returns the JSON at path in raw, a key of an object at each step, or "" when there is none.
func jsonAt(raw json.RawMessage, path ...string) string {
	GinkgoHelper()
	for _, key := range path {
		var object map[string]json.RawMessage
		Expect(json.Unmarshal(raw, &object)).To(Succeed())
		raw = object[key]
	}
	return string(raw)
}

// e2eZoneSettings are the zone settings the ZoneSettings specs write, each at
// the value a zone nobody has configured holds, as JSON.
var e2eZoneSettings = map[string]string{
	"always_use_https": `"off"`,
	"min_tls_version":  `"1.0"`,
	"security_level":   `"medium"`,
}

// zoneSettings returns the values the zone holds of e2eZoneSettings, as JSON.
func (api *cloudflareAPI) zoneSettings(ctx context.Context, zoneID string) map[string]string {
	GinkgoHelper()
	values := map[string]string{}
	for id := range e2eZoneSettings {
		var params zones.SettingGetParams
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		setting, err := api.settings.Get(ctx, id, params)
		Expect(err).NotTo(HaveOccurred())
		var read struct {
			Value json.RawMessage `json:"value"`
		}
		Expect(json.Unmarshal([]byte(setting.JSON.RawJSON()), &read)).To(Succeed())
		values[id] = string(read.Value)
	}
	return values
}

// cleanupZoneSettings writes each of e2eZoneSettings back to the value the
// run found, as the reset of a ZoneSettings does. It only reports problems: it
// runs after the specs, whether or not they passed.
func cleanupZoneSettings(ctx context.Context, api *cloudflareAPI, zoneID string) {
	for id, value := range e2eZoneSettings {
		var text string
		if err := json.Unmarshal([]byte(value), &text); err != nil {
			GinkgoWriter.Printf("cleanup: zone setting %s is not a string, which is all this writes back: %v\n", id, err)
			continue
		}
		var params zones.SettingEditParams
		params.ZoneID.Value, params.ZoneID.Present = zoneID, true
		var body zones.SettingEditParamsBodyValue
		body.Value.Value, body.Value.Present = shared.UnionString(text), true
		params.Body = body
		if _, err := api.settings.Edit(ctx, id, params); err != nil {
			GinkgoWriter.Printf("cleanup: writing zone setting %s back: %v\n", id, err)
		}
	}
}
