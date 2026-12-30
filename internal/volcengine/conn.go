package volcengine

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

type OpsCredential map[string][]byte

func (c *OpsCredential) Bytes(key string) []byte {
	if c == nil {
		return nil
	}
	return (*c)[key]
}

func (c *OpsCredential) Visit(visit func([]byte)) {
	if c != nil {
		for _, value := range *c {
			visit(value)
		}
	}
}

func redactJSON(data []byte, credential *OpsCredential) ([]byte, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	var value any
	if decoder.Decode(&value) != nil || decoder.Decode(&struct{}{}) != io.EOF {
		return nil, errUncertainOutcome
	}
	var fields [][]byte
	credential.Visit(func(field []byte) { fields = append(fields, field) })
	return json.Marshal(redact(value, fields...))
}

type Requester func(*http.Request) (*http.Response, error)

type Outcome struct {
	Status string          `json:"status"`
	Result json.RawMessage `json:"result,omitempty"`
}

type UpstreamError struct {
	Status     int
	VendorCode string
	Reason     string
}

func (e *UpstreamError) Error() string {
	return "ops upstream status " + strconv.Itoa(e.Status)
}

var (
	errUncertainOutcome = errors.New("could not confirm ops upstream outcome")
	errBadReply         = errors.New("invalid ops upstream response")
	ErrInput            = errors.New("mcp_input_invalid")
	ErrUnknownTool      = errors.New("mcp_tool_unknown")
	ErrPreviewStale     = errors.New("ops_preview_stale")
)

const responseLimit = 1 << 20

type entry struct {
	Hosts   []string
	Regions []string
}

func (entry entry) AllowsHost(host string) bool {
	for _, allowed := range entry.Hosts {
		if host == allowed {
			return true
		}
		prefix, suffix, wildcard := strings.Cut(allowed, "*")
		if wildcard && len(host) > len(prefix)+len(suffix) &&
			strings.HasPrefix(host, prefix) && strings.HasSuffix(host, suffix) &&
			!strings.Contains(host[len(prefix):len(host)-len(suffix)], ".") {
			return true
		}
	}
	return false
}

type transport struct {
	do    Requester
	entry entry
}

func (tr transport) request(req *http.Request, credential *OpsCredential) (int, []byte, error) {
	if req.URL.Scheme != "https" || req.URL.User != nil || !tr.entry.AllowsHost(req.URL.Hostname()) {
		return 0, nil, ErrInput
	}
	resp, err := tr.do(req)
	if err != nil {
		return 0, nil, upstreamRequestError(err)
	}
	defer resp.Body.Close()
	status := resp.StatusCode
	success := status >= 200 && status < 300
	body, err := io.ReadAll(io.LimitReader(resp.Body, responseLimit+1))
	defer clear(body)
	if err != nil || len(body) > responseLimit {
		if !success {
			return status, []byte("{}"), nil
		}
		return status, nil, upstreamRequestError(err)
	}
	if status == http.StatusNoContent || status == http.StatusResetContent {
		return status, []byte("{}"), nil
	}
	clean, err := redactJSON(body, credential)
	if err != nil && !success {
		return status, []byte("{}"), nil
	}
	return status, clean, err
}

func upstreamRequestError(err error) error {
	// Keep the interruption cause without exposing details of the request.
	var networkError net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return context.Canceled
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &networkError) && networkError.Timeout():
		return context.DeadlineExceeded
	default:
		return errUncertainOutcome
	}
}

func decodeArgs(raw json.RawMessage, dest any) error {
	if len(raw) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(dest); err != nil {
		return ErrInput
	}
	return nil
}

func moneyMinor(value json.Number, scale int64, currency string) *Money {
	number, ok := new(big.Rat).SetString(string(value))
	if !ok || currency == "" {
		return nil
	}
	number.Mul(number, new(big.Rat).SetInt64(scale*100))
	whole, remainder := new(big.Int), new(big.Int)
	whole.QuoRem(number.Num(), number.Denom(), remainder)
	if remainder.Abs(remainder).Lsh(remainder, 1).Cmp(number.Denom()) >= 0 {
		whole.Add(whole, big.NewInt(int64(number.Sign())))
	}
	if !whole.IsInt64() {
		return nil
	}
	return &Money{AmountMinor: whole.Int64(), Currency: currency}
}

func nextPage(cursor string) (int, error) {
	if cursor == "" {
		return 1, nil
	}
	page, err := strconv.Atoi(cursor)
	if err != nil || page <= 0 || page > 10000 {
		return 0, ErrInput
	}
	return page, nil
}

type cloudArgs struct {
	QuoteID       string   `json:"quoteId"`
	ServerID      string   `json:"serverId"`
	Region        string   `json:"region"`
	Zone          string   `json:"zone"`
	InstanceID    string   `json:"instanceId"`
	InstanceType  string   `json:"instanceType"`
	Image         string   `json:"image"`
	DiskGiB       int      `json:"diskGiB"`
	BandwidthMbps int      `json:"bandwidthMbps"`
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	Cursor        string   `json:"cursor"`
	Domain        string   `json:"domain"`
	UserData      string   `json:"userData"`
	SSHCIDRs      []string `json:"sshCidrs"`
	DeleteDisks   *bool    `json:"deleteDisks"`
}

type cloudQuote struct {
	OpsPreview
	HashFields   []any           `json:"hashFields"`
	Spec         *cloudQuoteSpec `json:"spec,omitempty"`
	DeleteGroups []string        `json:"deleteGroups,omitempty"`
}

type cloudQuoteSpec struct {
	Region       string   `json:"region,omitempty"`
	Image        string   `json:"image,omitempty"`
	Zone         string   `json:"zone,omitempty"`
	InstanceType string   `json:"instanceType,omitempty"`
	SSHCIDRs     []string `json:"sshCidrs,omitempty"`
}

type cloudCreated struct {
	InstanceID string `json:"instanceId"`
	Region     string `json:"region"`
}

type reconcileKey struct{}

type ReconcileTarget struct {
	Region       string   `json:"region"`
	InstanceID   string   `json:"instanceId"`
	DeleteGroups []string `json:"deleteGroups,omitempty"`
	ReleaseEIPID string   `json:"releaseEipId,omitempty"`
	NeedsEIP     bool     `json:"needsEip,omitempty"`
}

func WithReconcileTarget(ctx context.Context, target ReconcileTarget) context.Context {
	return context.WithValue(ctx, reconcileKey{}, target)
}

func reconcileTarget(ctx context.Context) ReconcileTarget {
	target, _ := ctx.Value(reconcileKey{}).(ReconcileTarget)
	return target
}

func topBillItems(items []OpsBillItem) []OpsBillItem {
	slices.SortStableFunc(items, func(x, y OpsBillItem) int {
		return cmp.Compare(y.Amount.AmountMinor, x.Amount.AmountMinor)
	})
	return items[:min(len(items), 20)]
}

func hmac256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(message))
	return mac.Sum(nil)
}

func validRegion(region string) bool {
	if region == "" || len(region) > 35 {
		return false
	}
	return !strings.ContainsFunc(region, func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-')
	})
}

func billForecast(current *Money, now time.Time) *Money {
	if current == nil {
		return nil
	}
	days := time.Date(now.Year(), now.Month()+1, 0, 0, 0, 0, 0, now.Location()).Day()
	return &Money{Currency: current.Currency, AmountMinor: current.AmountMinor * int64(days) / int64(now.Day())}
}

// opsPublicAddresses accepts only fields labeled as public addresses by the provider.
func opsPublicAddresses(public []string, elastic string) []string {
	var addresses []string
	for _, value := range append(slices.Clone(public), elastic) {
		ip, err := netip.ParseAddr(value)
		ip = ip.Unmap()
		if err != nil || !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.Zone() != "" {
			continue
		}
		if address := ip.String(); !slices.Contains(addresses, address) {
			addresses = append(addresses, address)
		}
	}
	return addresses
}
