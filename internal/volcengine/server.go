package volcengine

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/server"
)

//go:embed tools.json
var toolsJSON []byte

const (
	reconcileTool         = "reconcile"
	defaultToolTimeoutSec = 30
	responseMargin        = 2 * time.Second
)

var reconcileIdentifier = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

type toolDefinition struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"inputSchema"`
	Reconcilable bool            `json:"reconcilable"`
}

func New(manifestJSON []byte, requester Requester) (*server.Server, error) {
	var manifest struct {
		Name       string `json:"name"`
		Version    string `json:"version"`
		Extensions struct {
			Kite struct {
				Tools map[string]struct {
					TimeoutSec int `json:"timeoutSec"`
				} `json:"tools"`
			} `json:"com.lumenlan.kite"`
		} `json:"extensions"`
	}
	if err := json.Unmarshal(manifestJSON, &manifest); err != nil {
		return nil, err
	}
	var config struct {
		entry
		Tools []toolDefinition `json:"tools"`
	}
	if err := json.Unmarshal(toolsJSON, &config); err != nil {
		return nil, err
	}
	tools := make([]server.Tool, 0, len(config.Tools))
	reconcilable := make(map[string]bool)
	for _, tool := range config.Tools {
		timeoutSec := manifest.Extensions.Kite.Tools[tool.Name].TimeoutSec
		if timeoutSec == 0 {
			timeoutSec = defaultToolTimeoutSec
		}
		timeout := time.Duration(timeoutSec)*time.Second - responseMargin
		do := requester
		if do == nil {
			client := &http.Client{
				Timeout: timeout,
				CheckRedirect: func(*http.Request, []*http.Request) error {
					return http.ErrUseLastResponse
				},
			}
			do = client.Do
		}
		connector := volcengine{transport{do: do, entry: config.entry}}
		if tool.Reconcilable {
			reconcilable[tool.Name] = true
		}
		tools = append(tools, server.Tool{
			Name: tool.Name, Description: tool.Description, InputSchema: tool.InputSchema,
			Call: func(ctx context.Context, call server.Call) (server.Result, error) {
				result, err := connector.invoke(ctx, call, reconcilable, timeout)
				if err != nil {
					var input *InputFieldError
					if errors.As(err, &input) {
						return inputFailure(input), nil
					}
					return server.Result{}, failureCode(err)
				}
				return server.Result{StructuredContent: result}, nil
			},
		})
	}
	return server.New(manifest.Name, manifest.Version, tools)
}

func (c volcengine) invoke(ctx context.Context, call server.Call, reconcilable map[string]bool, timeout time.Duration) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var callID string
	if raw := call.Meta[server.MetaCallID]; len(raw) > 0 && json.Unmarshal(raw, &callID) != nil {
		return nil, ErrInput
	}
	var credentials map[string]json.RawMessage
	raw := call.Meta[server.MetaCredentials]
	if len(raw) > 0 && json.Unmarshal(raw, &credentials) != nil {
		return nil, ErrInput
	}
	defer func() {
		for _, field := range credentials {
			clear(field)
		}
	}()
	credential := make(OpsCredential, 2)
	defer credential.Visit(clearCredential)
	for _, key := range []string{"access_key_id", "access_key_secret"} {
		var value string
		if json.Unmarshal(credentials[key], &value) != nil || value == "" {
			return nil, ErrInput
		}
		credential[key] = []byte(value)
	}

	if call.Name == reconcileTool {
		raw := call.Meta[server.MetaReconcile]
		if len(raw) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
			return json.Marshal(Outcome{Status: "unknown"})
		}
		var original struct {
			CallID    string          `json:"callId"`
			Tool      string          `json:"tool"`
			Status    string          `json:"status"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(raw, &original) != nil || original.CallID == "" ||
			!reconcilable[original.Tool] || callID != "" && callID != original.CallID ||
			original.Status != "unknown" && original.Status != "succeeded" {
			return nil, ErrInput
		}
		if original.Status == "succeeded" {
			return json.Marshal(Outcome{Status: "succeeded"})
		}
		var args struct{ Region, InstanceID string }
		_ = json.Unmarshal(original.Arguments, &args)
		target := ReconcileTarget{Region: args.Region, InstanceID: args.InstanceID}
		if original.Tool == "ensure_network" {
			target.InstanceID = ""
		}
		if original.Tool == "start_server" && target.Region == "" {
			target.Region = "cn-beijing"
		}
		if !reconcileIdentifier.MatchString(target.Region) ||
			original.Tool != "ensure_network" && !reconcileIdentifier.MatchString(target.InstanceID) {
			return json.Marshal(Outcome{Status: "unknown"})
		}
		outcome, err := c.Reconcile(WithReconcileTarget(ctx, target), &credential, original.Tool, original.CallID)
		if err != nil {
			return nil, err
		}
		return json.Marshal(outcome)
	}

	var preview struct {
		Spec *cloudQuoteSpec `json:"spec"`
	}
	rawPreview, hasPreview := call.Meta[server.MetaPreview]
	if hasPreview {
		trimmed := bytes.TrimSpace(rawPreview)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || json.Unmarshal(rawPreview, &preview) != nil {
			return nil, ErrInput
		}
	}
	ctx = withFrozenPreview(ctx, frozenPreview{present: hasPreview, spec: preview.Spec})
	return c.Call(ctx, &credential, call.Name, call.Arguments, callID)
}

func inputFailure(err *InputFieldError) server.Result {
	detail := struct {
		Code  string `json:"code"`
		Field string `json:"field,omitempty"`
	}{Code: "mcp_input_invalid", Field: err.Field}
	text := err.Message
	if text == "" {
		text = ErrInput.Error()
	}
	content, _ := json.Marshal(map[string]string{"type": "text", "text": text})
	return server.Result{
		Content:           []json.RawMessage{content},
		StructuredContent: detail,
		IsError:           true,
	}
}

func clearCredential(value []byte) { clear(value) }

type operationCode string

func (code operationCode) Code() string  { return string(code) }
func (code operationCode) Error() string { return string(code) }

func failureCode(err error) operationCode {
	var upstream *UpstreamError
	var coded operationCode
	switch {
	case errors.As(err, &coded):
		return coded
	case errors.Is(err, ErrInput), errors.Is(err, ErrUnknownTool):
		return "mcp_input_invalid"
	case errors.Is(err, ErrInstanceMissing):
		return "not_found"
	case errors.Is(err, ErrPreviewStale):
		return "ops_preview_stale"
	case errors.As(err, &upstream):
		switch upstream.VendorCode {
		case "server_sold_out", "Zone.NotOnSale", "OperationDenied.NoStock", "InsufficientResource", "Insufficient.InstanceCapacity":
			return "server_sold_out"
		case "InsufficientBalance", "InvalidBalance", "Account.Arrearage", "Insufficient.Balance":
			return "server_insufficient_balance"
		case "QuotaExceeded", "QuotaExceeded.Instance", "QuotaExceeded.InstanceType", "QuotaExceeded.MaximumEipInterfaceLimit":
			return "server_quota_exceeded"
		case "InvalidAccessKey", "SignatureDoesNotMatch", "InvalidCredential":
			return "credential_rejected"
		case "AccessDenied", "OperationDenied.AccountWeakVerified":
			return "ops_permission_denied"
		case "server_billing_unknown", "ops_readback_mismatch":
			return operationCode(upstream.VendorCode)
		case "server_release_blocked", "InvalidOperation.DeletionProtection", "ChargeTypeViolation", "OperationDenied.DeletionProtection",
			"OperationDenied.PrePaid", "InvalidInstance.DeletionProtection", "InvalidInstanceChargeType.NotSupport":
			return "server_release_blocked"
		}
		if upstream.Status == http.StatusForbidden {
			return "ops_permission_denied"
		}
		if upstream.Status >= 500 {
			return "ops_outcome_unknown"
		}
	case errors.Is(err, errUncertainOutcome), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "ops_outcome_unknown"
	}
	return "ops_upstream_rejected"
}
