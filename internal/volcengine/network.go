package volcengine

import (
	"encoding/json"
	"fmt"
	"math/big"
	"net/netip"
	"slices"
	"strings"
)

// InputFieldError is an input problem tied to one argument of a tool call.
// The server returns its Field next to mcp_input_invalid and its Message as
// the human-readable text instead of only the bare error code.
type InputFieldError struct {
	Field   string
	Message string
}

func (e *InputFieldError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Field != "" {
		return ErrInput.Error() + ": " + e.Field
	}
	return ErrInput.Error()
}

func (e *InputFieldError) Unwrap() error { return ErrInput }

var ipv4MappedPrefix = netip.MustParsePrefix("::ffff:0.0.0.0/96")

const (
	sshCidrsMissingMessage    = "缺少 sshCidrs：必须提供至少一个具体的 SSH 来源网段（IPv4 或 IPv6 CIDR，例如 203.0.113.10/32），不能留空，也不会默认对全网开放。 Missing sshCidrs: provide at least one specific IPv4 or IPv6 source CIDR such as 203.0.113.10/32; empty input is rejected and port 22 is never opened to the entire internet."
	sshCidrsWholeNetMessage   = "sshCidrs 拒绝对全网开放：0.0.0.0/0、::/0 等 /0 网段或拆分组合覆盖整个 IPv4/IPv6 地址空间的网段均不允许。 sshCidrs refuses to open SSH to the whole internet: /0 prefixes such as 0.0.0.0/0 and ::/0, or a split combination that covers the entire IPv4/IPv6 address space, are not allowed."
	sshCidrsIPv4MappedMessage = "sshCidrs 拒绝 IPv4-mapped IPv6 地址或覆盖 ::ffff:0.0.0.0/96 区段的前缀（例如 ::ffff:203.0.113.10/128、::/80）：请改用标准 IPv4 或 IPv6 CIDR。 sshCidrs refuses IPv4-mapped IPv6 addresses and prefixes that cover ::ffff:0.0.0.0/96 (such as ::ffff:203.0.113.10/128 or ::/80); use a standard IPv4 or IPv6 CIDR instead."
)

func sshCidrsInvalidMessage(value string) string {
	return fmt.Sprintf("sshCidrs 中有无效的 CIDR %q：每条必须是标准 IPv4 或 IPv6 前缀，不能为空串或带 zone。 Invalid CIDR in sshCidrs: %q. Each entry must be a standard IPv4 or IPv6 prefix with no zone.", value, value)
}

type ipRange struct {
	lo, hi *big.Int
}

// normalizeSSHCIDRs trims, parses, masks, deduplicates and sorts SSH source
// CIDRs. It refuses an empty list, /0 prefixes, IPv4-mapped IPv6 addresses or
// prefixes covering ::ffff:0.0.0.0/96, and combinations that cover the entire
// IPv4 or IPv6 address space together.
func normalizeSSHCIDRs(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsMissingMessage}
	}
	seen := make(map[string]bool, len(raw))
	normalized := make([]string, 0, len(raw))
	var ipv4, ipv6 []ipRange
	mapped := false
	for _, entry := range raw {
		value := strings.TrimSpace(entry)
		if value == "" {
			return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsInvalidMessage(value)}
		}
		prefix, err := netip.ParsePrefix(value)
		if err != nil || prefix.Addr().Zone() != "" {
			return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsInvalidMessage(value)}
		}
		if prefix.Bits() == 0 {
			return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsWholeNetMessage}
		}
		if prefix.Addr().Is4In6() {
			mapped = true
		}
		masked := prefix.Masked()
		if masked.Addr().Is6() && masked.Overlaps(ipv4MappedPrefix) {
			mapped = true
		}
		text := masked.String()
		if seen[text] {
			continue
		}
		seen[text] = true
		normalized = append(normalized, text)
		r := prefixRange(masked)
		if masked.Addr().Is4() {
			ipv4 = append(ipv4, r)
		} else {
			ipv6 = append(ipv6, r)
		}
	}
	if coversWholeSpace(ipv4, 32) || coversWholeSpace(ipv6, 128) {
		return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsWholeNetMessage}
	}
	if mapped {
		return nil, &InputFieldError{Field: "sshCidrs", Message: sshCidrsIPv4MappedMessage}
	}
	slices.Sort(normalized)
	return slices.Compact(normalized), nil
}

func prefixRange(prefix netip.Prefix) ipRange {
	addr := prefix.Addr()
	var raw []byte
	totalBits := 128
	if addr.Is4() {
		bytes := addr.As4()
		raw = bytes[:]
		totalBits = 32
	} else {
		bytes := addr.As16()
		raw = bytes[:]
	}
	lo := new(big.Int).SetBytes(raw)
	hostBits := totalBits - prefix.Bits()
	size := new(big.Int).Lsh(big.NewInt(1), uint(hostBits))
	hi := new(big.Int).Add(lo, size)
	hi.Sub(hi, big.NewInt(1))
	return ipRange{lo: lo, hi: hi}
}

func coversWholeSpace(ranges []ipRange, bits int) bool {
	if len(ranges) == 0 {
		return false
	}
	slices.SortFunc(ranges, func(a, b ipRange) int { return a.lo.Cmp(b.lo) })
	maximum := new(big.Int).Lsh(big.NewInt(1), uint(bits))
	maximum.Sub(maximum, big.NewInt(1))
	one := big.NewInt(1)
	mergedLo := new(big.Int).Set(ranges[0].lo)
	mergedHi := new(big.Int).Set(ranges[0].hi)
	for _, r := range ranges[1:] {
		next := new(big.Int).Add(mergedHi, one)
		if r.lo.Cmp(next) <= 0 {
			if r.hi.Cmp(mergedHi) > 0 {
				mergedHi.Set(r.hi)
			}
			continue
		}
		if mergedLo.Sign() == 0 && mergedHi.Cmp(maximum) == 0 {
			return true
		}
		mergedLo.Set(r.lo)
		mergedHi.Set(r.hi)
	}
	return mergedLo.Sign() == 0 && mergedHi.Cmp(maximum) == 0
}

func validateEnsureNetworkRawArgs(raw json.RawMessage) error {
	if len(raw) == 0 {
		return nil
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil
	}
	value, ok := fields["sshCidrs"]
	if !ok {
		return nil
	}
	var items []json.RawMessage
	if json.Unmarshal(value, &items) != nil {
		return &InputFieldError{Field: "sshCidrs", Message: sshCidrsInvalidMessage(string(value))}
	}
	for _, item := range items {
		var entry string
		if json.Unmarshal(item, &entry) != nil {
			return &InputFieldError{Field: "sshCidrs", Message: sshCidrsInvalidMessage(string(item))}
		}
	}
	return nil
}

func prepareEnsureNetworkInput(input cloudArgs) (cloudArgs, error) {
	if strings.TrimSpace(input.Region) == "" {
		return input, &InputFieldError{
			Field:   "region",
			Message: "缺少 region：请填写火山引擎地域（例如 cn-beijing）。 Missing region: provide a Volcano Engine region such as cn-beijing.",
		}
	}
	if !validRegion(input.Region) {
		return input, &InputFieldError{
			Field:   "region",
			Message: "region 格式无效：只能包含小写字母、数字和连字符（例如 cn-beijing）。 Invalid region: use lowercase letters, digits and hyphens, such as cn-beijing.",
		}
	}
	if strings.TrimSpace(input.InstanceType) == "" {
		return input, &InputFieldError{
			Field:   "instanceType",
			Message: "缺少 instanceType：请填写实例规格（例如 ecs.g3i.large）。 Missing instanceType: provide an instance type such as ecs.g3i.large.",
		}
	}
	cidrs, err := normalizeSSHCIDRs(input.SSHCIDRs)
	if err != nil {
		return input, err
	}
	input.SSHCIDRs = cidrs
	return input, nil
}

func networkPreview(in cloudArgs) (json.RawMessage, error) {
	parts := []string{in.Region}
	if in.Zone != "" {
		parts = append(parts, in.Zone)
	}
	parts = append(parts, in.InstanceType)
	config := strings.Join(parts, " · ")
	cidrs := strings.Join(in.SSHCIDRs, ", ")
	view := cloudQuote{
		OpsPreview: OpsPreview{
			Summary: LocalText{ZH: "准备网络（放开 SSH 22 端口）", EN: "Prepare network (open SSH port 22)"},
			Lines: []LocalText{
				{ZH: config, EN: config},
				{ZH: "允许 SSH 登录的来源：" + cidrs, EN: "SSH allowed from: " + cidrs},
				{
					ZH: "若目标地域或可用区没有默认子网，可能新建专有网络（VPC）和子网；该操作还会新建安全组并添加 SSH 22 端口入站放行规则。",
					EN: "If the target region or zone has no default subnet, this may create a VPC and subnet; it also creates a security group and adds inbound SSH port 22 rules.",
				},
			},
		},
		HashFields: []any{in.Region, in.Zone, in.InstanceType, in.SSHCIDRs},
		Spec:       &cloudQuoteSpec{Region: in.Region, Zone: in.Zone, InstanceType: in.InstanceType, SSHCIDRs: in.SSHCIDRs},
	}
	return json.Marshal(view)
}
