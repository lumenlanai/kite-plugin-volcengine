package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/pluginsdk/contract"
	"github.com/lumenlanai/kite/pluginsdk/manifest"
)

func TestContract(t *testing.T) {
	contract.Run(t, contract.Options{Root: ".", Calls: []contract.Call{{
		Server: "volcengine", Tool: "get_account", Check: func(t *testing.T, raw json.RawMessage, err error) {
			if err != nil {
				t.Fatal(err)
			}
			var reply toolReply
			if err := json.Unmarshal(raw, &reply); err != nil {
				t.Fatal(err)
			}
			if !reply.IsError || reply.Code() != "mcp_input_invalid" {
				t.Fatalf("expected credentials error, got %s", raw)
			}
		},
	}}})

	// The fixture records the 30db0f6 catalog schemas independently of the
	// manifest and the runtime declarations.
	fixture, err := os.ReadFile("testdata/catalog-schemas.json")
	if err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal(fixture, &want); err != nil {
		t.Fatal(err)
	}
	plugin, err := newPlugin(nil)
	if err != nil {
		t.Fatal(err)
	}
	var listed struct {
		Result struct {
			Tools []struct {
				Name        string `json:"name"`
				InputSchema any    `json:"inputSchema"`
			} `json:"tools"`
		} `json:"result"`
	}
	raw := plugin.Handle(t.Context(), []byte(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	got := make(map[string]any)
	for _, tool := range listed.Result.Tools {
		got[tool.Name] = tool.InputSchema
	}
	delete(got, "reconcile")
	for _, name := range []string{"ensure_network", "preview_ensure_network"} {
		schema, _ := got[name].(map[string]any)
		properties, _ := schema["properties"].(map[string]any)
		sshCidrs, _ := properties["sshCidrs"].(map[string]any)
		description, _ := sshCidrs["description"].(string)
		for _, fragment := range []string{"203.0.113.10/32", "0.0.0.0/0", "::/0"} {
			if !strings.Contains(description, fragment) {
				t.Errorf("%s sshCidrs description is missing %q", name, fragment)
			}
		}
	}
	if len(got) != len(want) {
		t.Fatalf("catalog tool count = %d, want %d", len(got), len(want))
	}
	for name, schema := range want {
		if !reflect.DeepEqual(got[name], schema) {
			t.Errorf("%s schema = %#v, want %#v", name, got[name], schema)
		}
	}
}

func TestResourceActionManifest(t *testing.T) {
	pluginJSON, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	mcpJSON, err := os.ReadFile("mcp.json")
	if err != nil {
		t.Fatal(err)
	}
	m, err := manifest.Parse(pluginJSON, mcpJSON)
	if err != nil {
		t.Fatal(err)
	}
	if m.Protocol != "1.3" {
		t.Fatalf("plugin protocol = %q, want 1.3", m.Protocol)
	}
	if m.Version != "1.3.0" {
		t.Fatalf("plugin version = %q, want 1.3.0", m.Version)
	}
	if m.Extension.Description.ZH != "服务器、网络、费用" || m.Extension.Description.EN != "Servers, networks and billing" {
		t.Fatalf("plugin extension description = %+v", m.Extension.Description)
	}
	if err := m.Validate(); err != nil {
		t.Fatalf("manifest validation failed: %v", err)
	}
	for name, want := range map[string]struct {
		risk                   string
		confirmWrite, internal bool
		previewTool            string
		reconcilable           bool
	}{
		"ensure_network":         {"write", true, false, "preview_ensure_network", true},
		"preview_ensure_network": {"read", false, true, "", false},
		"preview_start_server":   {"read", false, false, "", false},
		"start_server":           {"write", true, false, "preview_start_server", true},
		"preview_release_server": {"read", false, false, "", false},
		"release_server":         {"delete", false, false, "preview_release_server", true},
		"preview_stop_server":    {"read", false, true, "", false},
		"stop_server":            {"write", false, false, "preview_stop_server", true},
	} {
		tool, ok := m.Tools[name]
		if !ok {
			t.Fatalf("manifest is missing tool %s", name)
		}
		if tool.Risk != want.risk || tool.ConfirmWrite != want.confirmWrite || tool.Internal != want.internal ||
			tool.PreviewTool != want.previewTool || tool.Reconcilable != want.reconcilable {
			t.Fatalf("tool %s card config = risk %q confirmWrite %v internal %v previewTool %q reconcilable %v, want %+v",
				name, tool.Risk, tool.ConfirmWrite, tool.Internal, tool.PreviewTool, tool.Reconcilable, want)
		}
	}
	previewNetwork := m.Tools["preview_ensure_network"]
	if previewNetwork.Label.ZH != "预览网络准备与放行来源" || previewNetwork.Label.EN != "Preview network setup and SSH sources" {
		t.Fatalf("preview_ensure_network label = %+v", previewNetwork.Label)
	}
	if ensureNetwork := m.Tools["ensure_network"]; ensureNetwork.TimeoutSec != 45 {
		t.Fatalf("ensure_network timeoutSec = %d, want 45", ensureNetwork.TimeoutSec)
	}
	want := map[string]*manifest.ResourceAction{
		"start_server": {Action: "start", Kinds: []string{"server"}, Arguments: map[string]json.RawMessage{
			"instanceId": json.RawMessage(`"$id"`),
			"region":     json.RawMessage(`"$region"`),
		}},
		"stop_server": {Action: "stop", Kinds: []string{"server"}, Arguments: map[string]json.RawMessage{
			"instanceId": json.RawMessage(`"$id"`),
			"region":     json.RawMessage(`"$region"`),
		}},
		"release_server": {Action: "release", Kinds: []string{"server"}, Arguments: map[string]json.RawMessage{
			"instanceId": json.RawMessage(`"$id"`),
			"region":     json.RawMessage(`"$region"`),
		}},
	}
	got := make(map[string]*manifest.ResourceAction)
	for name, tool := range m.Tools {
		if tool.ResourceAction != nil {
			got[name] = tool.ResourceAction
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("unexpected resource actions: %+v", got)
	}

	const badTool = "stop_server"
	tool := m.Tools[badTool]
	tool.ResourceAction.Action = "delete"
	m.Tools[badTool] = tool
	var invalid *manifest.InputError
	if err := m.Validate(); !errors.As(err, &invalid) || invalid.Field != "tools."+badTool+".resourceAction" {
		t.Fatalf("invalid action risk returned %v", err)
	}
}

// The fake service refuses the call and echoes the key back. The plugin tells a
// refused key from a missing permission and repeats neither half of the key.
func TestContractCredentialErrors(t *testing.T) {
	for _, tc := range []struct {
		vendor string
		status int
		want   string
	}{
		{"InvalidAccessKey", 401, "credential_rejected"},
		{"SignatureDoesNotMatch", 401, "credential_rejected"},
		{"InvalidCredential", 400, "credential_rejected"},
		{"AccessDenied", 403, "ops_permission_denied"},
		{"InvalidTimestamp", 400, "ops_upstream_rejected"},
		{"Unlisted", 401, "ops_upstream_rejected"},
	} {
		t.Run(tc.vendor, func(t *testing.T) {
			plugin := newFixturePlugin(t, func(*http.Request) (*http.Response, error) {
				body := fmt.Sprintf(`{"ResponseMetadata":{"Error":{"Code":%q,"Message":"fixture-ak fixture-sk"}}}`, tc.vendor)
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			reply := callTool(t, plugin, "get_account", "", "oc_account", nil, nil)
			requireCode(t, reply, tc.want)
			for _, secret := range []string{"fixture-ak", "fixture-sk"} {
				if strings.Contains(string(reply.Raw), secret) {
					t.Fatalf("reply repeats the key: %s", reply.Raw)
				}
			}
		})
	}
}
