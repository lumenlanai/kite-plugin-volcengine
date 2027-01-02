package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/lumenlanai/kite/pluginsdk/server"
)

func TestVolcengineReads(t *testing.T) {
	data, err := os.ReadFile("testdata/ops-volcengine.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures map[string]json.RawMessage
	if err := json.Unmarshal(data, &fixtures); err != nil {
		t.Fatal(err)
	}
	regions := []string{"cn-beijing", "cn-shanghai", "cn-guangzhou", "cn-hongkong", "ap-southeast-1", "ap-southeast-3"}
	const zeroInstances = `{"Result":{"Instances":[],"NextToken":""}}`

	for _, tc := range []struct {
		name, action string
		timeout      error
		wantPages    int
		region       string
		budget       time.Duration
	}{
		{"cancel ListProjects pagination", "ListProjects", nil, 1, "", 28 * time.Second},
		{"cancel DescribeInstances pagination", "DescribeInstances", nil, 1, "cn-beijing", 12 * time.Second},
		{"ListProjects request timeout", "ListProjects", context.DeadlineExceeded, 2, "", 28 * time.Second},
		{"DescribeInstances request timeout", "DescribeInstances", os.ErrDeadlineExceeded, 2, "cn-beijing", 12 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := time.Now()
			var pages int
			plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
				deadline, ok := req.Context().Deadline()
				if !ok || deadline.Before(started.Add(tc.budget)) || deadline.After(time.Now().Add(tc.budget)) {
					t.Errorf("expected a %s call budget, got deadline %v", tc.budget, deadline)
				}
				action := req.URL.Query().Get("Action")
				body := `{"Result":{"Total":1,"Projects":[{"ProjectName":"default"}]}}`
				if action == tc.action {
					pages++
					if tc.timeout != nil && pages == 2 {
						return nil, &url.Error{Op: req.Method, Err: tc.timeout}
					}
					if tc.timeout == nil {
						cancel()
					}
					if action == "ListProjects" {
						body = `{"Result":{"Total":2,"Projects":[{"ProjectName":"default"}]}}`
					} else {
						body = `{"Result":{"Instances":[{"InstanceId":"i-1"}],"NextToken":"more"}}`
					}
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			const requestJSON = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{
				"name":"list_resources","arguments":{"kind":"server","region":%q},
				"_meta":{%q:{"access_key_id":"fixture-ak","access_key_secret":"fixture-sk"}}
			}}`
			request := []byte(fmt.Sprintf(requestJSON, tc.region, server.MetaCredentials))
			var reply struct{ Result toolReply }
			if err := json.Unmarshal(plugin.Handle(ctx, request), &reply); err != nil {
				t.Fatal(err)
			}
			requireCode(t, reply.Result, "ops_outcome_unknown")
			if pages != tc.wantPages {
				t.Fatalf("requested %d %s pages, want %d", pages, tc.action, tc.wantPages)
			}
		})
	}

	for _, tc := range []struct {
		name, badRegion, tool string
		withRows, missingECS  bool
	}{
		{name: "billing JSON including zero month", tool: "get_billing"},
		{name: "two projects in all six regions", tool: "list_resources"},
		{name: "cloud disk uses TotalCount and ECS counts all pages", tool: "list_resources", withRows: true},
		{name: "HTTP 200 metadata error makes one kind unreachable", tool: "list_resources", badRegion: "cn-shanghai"},
		{name: "missing ECS result makes servers unreachable", tool: "list_resources", missingECS: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			requests, rejected := map[string]int{}, ""
			plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				auth := req.Header.Get("Authorization")
				action := query.Get("Action")
				status, body := http.StatusOK, ""
				if action == rejected {
					return &http.Response{StatusCode: http.StatusUnauthorized, Body: io.NopCloser(strings.NewReader(`{"ResponseMetadata":{"Error":{"Code":"InvalidAccessKey"}}}`))}, nil
				}
				switch action {
				case "QueryBalanceAcct", "ListBillOverviewByProd":
					if req.Method != http.MethodPost || req.Header.Get("Content-Type") != "application/json" ||
						req.URL.Host != "billing.volcengineapi.com" || query.Get("Version") != "2022-01-01" || !strings.Contains(auth, "/cn-north-1/billing/request") {
						return nil, errors.New("wrong billing transport")
					}
					raw, err := io.ReadAll(req.Body)
					if err != nil {
						return nil, err
					}
					if action == "QueryBalanceAcct" {
						if string(raw) != `{}` {
							return nil, errors.New("unexpected balance request")
						}
						body = string(fixtures["balance"])
						break
					}
					var bill struct {
						BillPeriod    string
						Offset, Limit int
					}
					if json.Unmarshal(raw, &bill) != nil || bill.Offset != 0 || bill.Limit != 100 || query.Has("BillPeriod") {
						return nil, errors.New("invalid bill JSON parameters")
					}
					now := time.Now().UTC()
					switch bill.BillPeriod {
					case now.Format("2006-01"):
						body = string(fixtures["emptyBill"])
					case time.Date(now.Year(), now.Month()-1, 1, 0, 0, 0, 0, time.UTC).Format("2006-01"):
						body = string(fixtures["bill"])
					default:
						return nil, errors.New("incorrect billing period")
					}
				case "ListProjects":
					if req.Method != http.MethodGet || req.URL.Host != "iam.volcengineapi.com" || query.Get("Version") != "2021-08-01" || !strings.Contains(auth, "/cn-north-1/iam/request") {
						return nil, errors.New("wrong IAM transport")
					}
					switch query.Get("Offset") {
					case "0":
						body = `{"Result":{"Total":2,"Projects":[{"ProjectName":"lumenlan"}]}}`
					case "1":
						body = `{"Result":{"Total":2,"Projects":[{"ProjectName":"default"}]}}`
					}
				case "DescribeVpcs":
					body = `{"Result":{"TotalCount":1,"Vpcs":[{"VpcId":"vpc-fixture"}]}}`
				case "DescribeInstances", "DescribeVolumes", "DescribeSnapshots":
					scope := strings.Split(strings.SplitN(auth, ",", 2)[0], "/")
					if len(scope) != 5 || !slices.Contains(regions, scope[2]) {
						return nil, errors.New("wrong resource signing region")
					}
					region, service := scope[2], scope[3]
					params := query
					if action == "DescribeInstances" {
						if region == "ap-southeast-3" {
							if req.Method != http.MethodGet || req.URL.Host != "ecs.ap-southeast-3.volcengineapi.com" {
								return nil, errors.New("wrong Jakarta ECS endpoint")
							}
						} else {
							if req.Method != http.MethodPost || req.URL.Host != "open.volcengineapi.com" || req.ParseForm() != nil {
								return nil, errors.New("wrong ECS form transport")
							}
							params = req.PostForm
						}
						if service != "ecs" || params.Get("MaxResults") != "50" {
							return nil, errors.New("wrong ECS signing service or request size")
						}
						body = zeroInstances
						if tc.missingECS && region == "cn-shanghai" {
							body = `{"Result":{}}`
						}
						if tc.withRows && region == "cn-beijing" && params.Get("ProjectName") == "default" {
							if params.Get("NextToken") == "" {
								body = `{"Result":{"Instances":[{"InstanceId":"i-1"}],"NextToken":"page-two"}}`
							} else {
								body = `{"Result":{"Instances":[{"InstanceId":"i-2"}],"NextToken":""}}`
							}
						}
					} else {
						if req.Method != http.MethodGet || service != "storage_ebs" || req.URL.Host != "open.volcengineapi.com" ||
							query.Get("PageNumber") != "1" || query.Get("PageSize") != "50" {
							return nil, errors.New("wrong cloud storage GET transport")
						}
						body = string(fixtures["disk"])
						switch {
						case action == "DescribeSnapshots" && region == "cn-beijing":
							status, body = http.StatusBadRequest, string(fixtures["snapshotNotActivated"])
						case action == "DescribeVolumes" && region == tc.badRegion:
							body = string(fixtures["diskHTTP200Error"])
						case action == "DescribeVolumes" && tc.withRows && region == "cn-beijing" && params.Get("ProjectName") == "default":
							body = `{"Result":{"TotalCount":5,"Volumes":[{"VolumeId":"vol-fixture"}]}}`
						}
					}
					project := params.Get("ProjectName")
					if project != "default" && project != "lumenlan" {
						return nil, errors.New("missing resource project")
					}
					mu.Lock()
					requests[action+"/"+region+"/"+project]++
					mu.Unlock()
				}
				if body == "" {
					return nil, errors.New("no matching fixture")
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			raw := requireResult(t, callTool(t, plugin, tc.tool, "", "", nil, nil))
			if tc.tool == "get_billing" {
				contains(t, raw, `"balance":{"amountMinor":7701,"currency":"CNY"}`)
				contains(t, raw, `"monthToDate":{"amountMinor":0,"currency":"CNY"}`)
				contains(t, raw, `"lastMonth":{"amountMinor":667,"currency":"CNY"}`)
				return
			}
			var got struct {
				Kinds []struct {
					Status string
					Count  *int
				}
				Total int
				Next  string
			}
			if err := json.Unmarshal(raw, &got); err != nil {
				t.Fatal(err)
			}
			if got, want := len(requests), 36; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if got, want := len(got.Kinds), 3; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			switch {
			case tc.badRegion != "":
				if got, want := got.Kinds[1].Status, "unreachable"; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				if got.Kinds[1].Count != nil {
					t.Fatalf("unreachable disks have a count: %s", raw)
				}
			case tc.missingECS:
				if got, want := got.Kinds[0].Status, "unreachable"; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				if got.Kinds[0].Count != nil {
					t.Fatalf("unreachable servers have a count: %s", raw)
				}
			case tc.withRows:
				contains(t, raw, `"kind":"server","status":"ok","count":2`)
				contains(t, raw, `"kind":"disk","status":"ok","count":5`)
				if got, want := got.Total, 7; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				if got, want := requests["DescribeInstances/cn-beijing/default"], 2; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				next, _ := json.Marshal(map[string]string{"cursor": got.Next})
				more := requireResult(t, callTool(t, plugin, tc.tool, string(next), "", nil, nil))
				contains(t, more, `"id":"i-2"`)
				contains(t, more, `"id":"vol-fixture"`)
				if strings.Contains(string(more), `"id":"i-1"`) {
					t.Fatalf("previous page item repeated: %s", more)
				}
				first := requireResult(t, callTool(t, plugin, tc.tool, `{"region":"cn-beijing"}`, "", nil, nil))
				var page struct{ Next string }
				_ = json.Unmarshal(first, &page)
				regionNext, _ := json.Marshal(map[string]string{"region": "cn-beijing", "cursor": page.Next})
				contains(t, requireResult(t, callTool(t, plugin, tc.tool, string(regionNext), "", nil, nil)),
					`"kinds":[{"kind":"server","status":"ok"},{"kind":"disk","status":"ok"},{"kind":"snapshot","status":"not_activated"}]`)
				for _, c := range []struct{ action, named, plain string }{
					{"ListProjects", `{"region":"cn-beijing"}`, ""},
					{"DescribeVolumes", `{"region":"cn-beijing"}`, ""},
					{"DescribeInstances", string(regionNext), string(next)},
				} {
					rejected = c.action
					requireCode(t, callTool(t, plugin, tc.tool, c.named, "", nil, nil), "credential_rejected")
					contains(t, requireResult(t, callTool(t, plugin, tc.tool, c.plain, "", nil, nil)), `"status":"unreachable"`)
				}
				rejected = ""
			default:
				if got, want := got.Total, 0; got != want {
					t.Errorf("got %v, want %v", got, want)
				}
				contains(t, raw, `"kind":"server","status":"ok","count":0`)
				contains(t, raw, `"kind":"disk","status":"ok","count":0`)
			}
			if got, want := got.Kinds[2].Status, "not_activated"; got != want {
				t.Errorf("got %v, want %v", got, want)
			}
			if got.Kinds[2].Count != nil {
				t.Fatalf("inactive snapshot has a count: %s", raw)
			}
			if strings.Contains(string(raw), `"regions"`) {
				t.Fatalf("a read without region lists regions: %s", raw)
			}
			clear(requests)
			beijing := requireResult(t, callTool(t, plugin, tc.tool, `{"region":"cn-beijing"}`, "", nil, nil))
			contains(t, beijing, `"regions":[{"id":"cn-beijing","name":{"zh":"北京","en":"Beijing"}}]`)
			total := 0
			for key, n := range requests {
				total += n
				if !strings.Contains(key, "/cn-beijing/") {
					t.Errorf("read outside Beijing: %s", key)
				}
			}
			if tc.name == "two projects in all six regions" && total != 6 {
				t.Errorf("got %v, want %v", total, 6)
			}
			contains(t, requireResult(t, callTool(t, plugin, tc.tool, `{"kind":"vpc","region":"cn-beijing"}`, "", nil, nil)),
				`"kinds":[{"kind":"vpc","status":"ok","count":1}]`)
			plugin = newFixturePlugin(t, func(*http.Request) (*http.Response, error) {
				return nil, errors.New("no upstream request expected")
			})
			all := requireResult(t, callTool(t, plugin, tc.tool, `{"kind":"region"}`, "", nil, nil))
			contains(t, all, `"rows":[],"fetchedAt"`)
			contains(t, all, `"regions":[{"id":"cn-beijing","name":{"zh":"北京","en":"Beijing"}},{"id":"cn-shanghai","name":{"zh":"上海","en":"Shanghai"}},{"id":"cn-guangzhou","name":{"zh":"广州","en":"Guangzhou"}},{"id":"cn-hongkong","name":{"zh":"中国香港","en":"Hong Kong (China)"}},{"id":"ap-southeast-1","name":{"zh":"柔佛","en":"Johor"}},{"id":"ap-southeast-3","name":{"zh":"雅加达","en":"Jakarta"}}]`)
			reply := callTool(t, plugin, tc.tool, `{"kind":"vpc","region":"cn-nowhere"}`, "", nil, nil)
			requireCode(t, reply, "mcp_input_invalid")
			contains(t, reply.Content, `"field":"region"`)
		})
	}
}

func TestVolcengineServerTransitions(t *testing.T) {
	const target = `{"region":"cn-beijing","instanceId":"i-fixture"}`
	var actions []string
	instanceGone := false
	var releaseStarted time.Time
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		if req.URL.Host != "open.volcengineapi.com" || req.Method != http.MethodPost || req.ParseForm() != nil {
			return nil, errors.New("wrong ECS transition transport")
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		body := `{"Result":{"RequestId":"fixture"}}`
		switch action {
		case "DescribeInstances":
			if req.PostForm.Get("InstanceIds.1") != "i-fixture" || !strings.Contains(req.Header.Get("Authorization"), "/cn-beijing/ecs/request") {
				return nil, errors.New("queried the wrong instance or region")
			}
			body = `{"Result":{"Instances":[{"InstanceId":"i-fixture","InstanceName":"fixture","InstanceTypeId":"ecs.fixture","ImageId":"image-fixture","Status":"Running"}]}}`
			if instanceGone {
				body = `{"Result":{"Instances":[]}}`
			}
		case "StartInstance", "StopInstance":
			if req.PostForm.Get("InstanceId") != "i-fixture" {
				return nil, errors.New("transition targeted the wrong instance")
			}
			if action == "StopInstance" {
				if req.PostForm.Get("StoppedMode") != "" || req.PostForm.Get("ForceStop") != "" {
					return nil, errors.New("stop sent an unexpected stop mode or force-stop parameter")
				}
				body = `{"ResponseMetadata":{"Error":{"Code":"AccessDenied","Message":"fixture"}}}`
			}
		case "DeleteInstance":
			deadline, ok := req.Context().Deadline()
			const budget = 43 * time.Second
			if !ok || deadline.Before(releaseStarted.Add(budget)) || deadline.After(time.Now().Add(budget)) {
				t.Errorf("expected a %s release budget, got deadline %v", budget, deadline)
			}
		default:
			return nil, errors.New("unexpected Volcano Engine action " + action)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	preview := requireResult(t, callTool(t, plugin, "preview_start_server", target, "oc_start", nil, nil))
	var startPreview struct {
		Summary struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"summary"`
		Lines []struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(preview, &startPreview); err != nil {
		t.Fatal(err)
	}
	if startPreview.Summary.ZH != "启动服务器" || startPreview.Summary.EN != "Start server" {
		t.Fatalf("preview_start_server summary = %+v, want 启动服务器 / Start server", startPreview.Summary)
	}
	if len(startPreview.Lines) != 2 ||
		startPreview.Lines[0].ZH != "fixture · ecs.fixture · cn-beijing" ||
		startPreview.Lines[0].EN != "fixture · ecs.fixture · cn-beijing" ||
		startPreview.Lines[1].ZH != "启动后可能产生费用，金额以火山引擎页面为准。" ||
		startPreview.Lines[1].EN != "Starting this server may incur charges; check the price in Volcano Engine." {
		t.Fatalf("preview_start_server lines = %+v", startPreview.Lines)
	}
	receipt := requireResult(t, callTool(t, plugin, "start_server", target, "oc_start", preview, nil))
	contains(t, receipt, `"RequestId":"fixture"`)
	requireCode(t, callTool(t, plugin, "stop_server", target, "oc_stop", nil, nil), "ops_permission_denied")
	startReadback := map[string]any{
		"callId": "oc_start", "tool": "start_server", "status": "unknown",
		"arguments": json.RawMessage(target), "preview": preview,
	}
	contains(t, requireResult(t, callTool(t, plugin, "reconcile", "", "oc_start", nil, startReadback)), `"status":"succeeded"`)
	network := map[string]any{
		"callId": "oc_network", "tool": "ensure_network", "status": "unknown",
		"arguments": json.RawMessage(`{"region":"cn-beijing","instanceType":"ecs.fixture"}`),
	}
	networkReceipt := requireResult(t, callTool(t, plugin, "reconcile", "", "oc_network", nil, network))
	contains(t, networkReceipt, `"status":"unknown"`)
	if strings.Contains(string(networkReceipt), "SecurityGroupID") {
		t.Fatalf("ensure_network reconcile reported a security group: %s", networkReceipt)
	}
	instanceGone = true
	release := map[string]any{
		"callId": "oc_release", "tool": "release_server", "status": "unknown",
		"arguments": json.RawMessage(target),
	}
	contains(t, requireResult(t, callTool(t, plugin, "reconcile", "", "oc_release", nil, release)), `"status":"succeeded"`)
	release["status"] = "succeeded"
	contains(t, requireResult(t, callTool(t, plugin, "reconcile", "", "oc_release", nil, release)), `"status":"succeeded"`)
	settled := map[string]any{"callId": "oc_start", "tool": "start_server", "status": "succeeded"}
	contains(t, requireResult(t, callTool(t, plugin, "reconcile", "", "oc_start", nil, settled)), `"status":"succeeded"`)
	for _, tool := range []string{"stop_server", "ensure_network", "start_server", "release_server"} {
		unresolved := map[string]any{"callId": "oc_pending", "tool": tool, "status": "unknown"}
		if tool == "start_server" {
			unresolved["preview"] = preview
		}
		if tool == "release_server" {
			unresolved["arguments"] = json.RawMessage(`{"region":"cn-beijing","instanceId":"i/invalid"}`)
		}
		otherPreview := json.RawMessage(`{"reconcile":{"region":"cn-beijing","instanceId":"i-fixture"}}`)
		result := requireResult(t, callTool(t, plugin, "reconcile", target, "oc_pending", otherPreview, unresolved))
		contains(t, result, `"status":"unknown"`)
	}
	if !slices.Equal(actions, []string{"DescribeInstances", "StartInstance", "StopInstance", "DescribeInstances", "DescribeInstances"}) {
		t.Fatalf("unexpected transition sequence %v", actions)
	}
	releaseStarted = time.Now()
	requireResult(t, callTool(t, plugin, "release_server", target, "oc_release", nil, nil))

	for _, tc := range []struct {
		name, body, code string
		status           int
	}{
		{"503", `{"ResponseMetadata":{"Error":{"Code":"InternalError"}}}`, "ops_outcome_unknown", http.StatusServiceUnavailable},
		{"truncated JSON", `{"Result":`, "ops_outcome_unknown", http.StatusOK},
		{"incomplete body", "", "ops_outcome_unknown", http.StatusOK},
		{"oversized body", strings.Repeat(" ", 1<<20) + "{}", "ops_outcome_unknown", http.StatusOK},
		{"connection interrupted", "", "ops_outcome_unknown", 0},
		{"mapped 4xx", `{"ResponseMetadata":{"Error":{"Code":"AccessDenied"}}}`, "ops_permission_denied", http.StatusBadRequest},
		{"mapped 503", `{"ResponseMetadata":{"Error":{"Code":"AccessDenied"}}}`, "ops_permission_denied", http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
				if req.URL.Query().Get("Action") != "StopInstance" {
					t.Fatal("expected a stop request")
				}
				if tc.status == 0 {
					return nil, &url.Error{Op: "Post", Err: io.ErrUnexpectedEOF}
				}
				var body io.Reader = strings.NewReader(tc.body)
				if tc.name == "incomplete body" {
					body = iotest.ErrReader(io.ErrUnexpectedEOF)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(body)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			requireCode(t, callTool(t, plugin, "stop_server", target, "oc_stop", nil, nil), tc.code)
		})
	}
}

func replyText(t *testing.T, reply toolReply) string {
	t.Helper()
	var response struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(reply.Raw, &response); err != nil {
		t.Fatal(err)
	}
	parts := make([]string, 0, len(response.Result.Content))
	for _, item := range response.Result.Content {
		parts = append(parts, item.Text)
	}
	return strings.Join(parts, "\n")
}

func TestEnsureNetworkSSHCIDRs(t *testing.T) {
	var actions, cidrs []string
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		body := ""
		switch action {
		case "DescribeSubnets":
			body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
		case "CreateSecurityGroup":
			body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
		case "AuthorizeSecurityGroupIngress":
			if req.PostForm.Get("SecurityGroupId") != "sg-fixture" || req.PostForm.Get("Protocol") != "tcp" ||
				req.PostForm.Get("PortStart") != "22" || req.PostForm.Get("PortEnd") != "22" || req.PostForm.Get("Policy") != "accept" {
				return nil, errors.New("invalid SSH ingress rule")
			}
			cidrs = append(cidrs, req.PostForm.Get("CidrIp"))
			body = `{"Result":{}}`
		default:
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	args := `{"region":"cn-beijing","zone":"cn-beijing-a","instanceType":"ecs.g3i.large","sshCidrs":["2001:DB8:0:0::1/64"," 203.0.113.10/24 ","2001:db8::1/64","203.0.113.10/24","198.51.100.7/32"]}`
	raw := requireResult(t, callTool(t, plugin, "ensure_network", args, "oc_network_ok", nil, nil))
	contains(t, raw, `"SecurityGroupID":"sg-fixture"`)
	if want := []string{"198.51.100.7/32", "2001:db8::/64", "203.0.113.0/24"}; !slices.Equal(cidrs, want) {
		t.Fatalf("AuthorizeSecurityGroupIngress CidrIp = %v, want %v", cidrs, want)
	}
	if want := []string{"DescribeSubnets", "CreateSecurityGroup", "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupIngress"}; !slices.Equal(actions, want) {
		t.Fatalf("unexpected VPC call sequence %v, want %v", actions, want)
	}

	for _, tc := range []struct {
		name, args, wantText, wantField string
	}{
		{"missing sshCidrs", `{"region":"cn-beijing","instanceType":"ecs.g3i.large"}`, "缺少 sshCidrs", "sshCidrs"},
		{"empty sshCidrs", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":[]}`, "缺少 sshCidrs", "sshCidrs"},
		{"null sshCidrs", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":null}`, "缺少 sshCidrs", "sshCidrs"},
		{"invalid CIDR", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["not-a-cidr"]}`, "无效的 CIDR", "sshCidrs"},
		{"blank CIDR", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["   "]}`, "无效的 CIDR", "sshCidrs"},
		{"IPv6 zone", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["fe80::1%eth0/64"]}`, "无效的 CIDR", "sshCidrs"},
		{"non-string element", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32",123]}`, "无效的 CIDR", "sshCidrs"},
		{"wrong type", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":"203.0.113.10/32"}`, "无效的 CIDR", "sshCidrs"},
		{"IPv4 /0", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["0.0.0.0/0"]}`, "拒绝对全网开放", "sshCidrs"},
		{"IPv6 /0", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::/0"]}`, "拒绝对全网开放", "sshCidrs"},
		{"split IPv4 /1", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["0.0.0.0/1","128.0.0.0/1"]}`, "拒绝对全网开放", "sshCidrs"},
		{"split IPv6 /1", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::/1","8000::/1"]}`, "拒绝对全网开放", "sshCidrs"},
		{"four IPv4 /2", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["0.0.0.0/2","64.0.0.0/2","128.0.0.0/2","192.0.0.0/2"]}`, "拒绝对全网开放", "sshCidrs"},
		{"IPv4-mapped /96", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::ffff:0.0.0.0/96"]}`, "IPv4-mapped", "sshCidrs"},
		{"split IPv4-mapped /97", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::ffff:0.0.0.0/97","::ffff:128.0.0.0/97"]}`, "IPv4-mapped", "sshCidrs"},
		{"IPv4 /1 plus IPv4-mapped /97", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["0.0.0.0/1","::ffff:128.0.0.0/97"]}`, "IPv4-mapped", "sshCidrs"},
		{"IPv4-mapped host /128", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::ffff:203.0.113.10/128"]}`, "IPv4-mapped", "sshCidrs"},
		{"IPv4-mapped /80", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::ffff:0.0.0.0/80"]}`, "IPv4-mapped", "sshCidrs"},
		{"IPv6 /80 covering IPv4-mapped", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["::/80"]}`, "IPv4-mapped", "sshCidrs"},
		{"missing region", `{"instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`, "region", "region"},
		{"missing instanceType", `{"region":"cn-beijing","sshCidrs":["203.0.113.10/32"]}`, "instanceType", "instanceType"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
				calls++
				return nil, fmt.Errorf("unexpected upstream call %s", req.URL.Query().Get("Action"))
			})
			reply := callTool(t, plugin, "ensure_network", tc.args, "oc_invalid", nil, nil)
			if !reply.IsError || reply.Code() != "mcp_input_invalid" {
				t.Fatalf("expected mcp_input_invalid, got %s", reply.Content)
			}
			var detail struct{ Code, Field string }
			if err := json.Unmarshal(reply.Content, &detail); err != nil {
				t.Fatal(err)
			}
			if detail.Code != "mcp_input_invalid" || detail.Field != tc.wantField {
				t.Fatalf("structuredContent = %s, want code mcp_input_invalid and field %s", reply.Content, tc.wantField)
			}
			text := replyText(t, reply)
			if text == "" || text == "mcp_input_invalid" || !strings.Contains(text, tc.wantText) {
				t.Fatalf("error text = %q, want explanation containing %q", text, tc.wantText)
			}
			if calls != 0 {
				t.Fatalf("invalid input made %d upstream calls, want 0", calls)
			}
		})
	}
}

func TestPreviewEnsureNetworkAndFrozenCheck(t *testing.T) {
	var actions, cidrs []string
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		action := req.URL.Query().Get("Action")
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		actions = append(actions, action)
		body := ""
		switch action {
		case "DescribeSubnets":
			body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
		case "CreateSecurityGroup":
			body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
		case "AuthorizeSecurityGroupIngress":
			cidrs = append(cidrs, req.PostForm.Get("CidrIp"))
			body = `{"Result":{}}`
		default:
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	args := `{"region":"cn-beijing","zone":"cn-beijing-a","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/24","2001:DB8::1/64"]}`
	preview := requireResult(t, callTool(t, plugin, "preview_ensure_network", args, "", nil, nil))
	if len(actions) != 0 {
		t.Fatalf("preview_ensure_network called upstream: %v", actions)
	}
	var got struct {
		Summary struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"summary"`
		Lines []struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"lines"`
		HashFields json.RawMessage `json:"hashFields"`
		Spec       struct {
			Region       string   `json:"region"`
			Zone         string   `json:"zone"`
			InstanceType string   `json:"instanceType"`
			SSHCIDRs     []string `json:"sshCidrs"`
		} `json:"spec"`
	}
	if err := json.Unmarshal(preview, &got); err != nil {
		t.Fatal(err)
	}
	if got.Summary.ZH != "准备网络（放开 SSH 22 端口）" || got.Summary.EN != "Prepare network (open SSH port 22)" {
		t.Fatalf("unexpected summary: %+v", got.Summary)
	}
	if len(got.Lines) != 3 ||
		got.Lines[0].ZH != "cn-beijing · cn-beijing-a · ecs.g3i.large" || got.Lines[0].EN != "cn-beijing · cn-beijing-a · ecs.g3i.large" ||
		got.Lines[1].ZH != "允许 SSH 登录的来源：2001:db8::/64, 203.0.113.0/24" ||
		got.Lines[1].EN != "SSH allowed from: 2001:db8::/64, 203.0.113.0/24" ||
		got.Lines[2].ZH != "若目标地域或可用区没有默认子网，可能新建专有网络（VPC）和子网；该操作还会新建安全组并添加 SSH 22 端口入站放行规则。" ||
		got.Lines[2].EN != "If the target region or zone has no default subnet, this may create a VPC and subnet; it also creates a security group and adds inbound SSH port 22 rules." {
		t.Fatalf("unexpected preview lines: %+v", got.Lines)
	}
	if want := `["cn-beijing","cn-beijing-a","ecs.g3i.large",["2001:db8::/64","203.0.113.0/24"]]`; string(got.HashFields) != want {
		t.Fatalf("hashFields = %s, want %s", got.HashFields, want)
	}
	if got.Spec.Region != "cn-beijing" || got.Spec.Zone != "cn-beijing-a" || got.Spec.InstanceType != "ecs.g3i.large" ||
		!slices.Equal(got.Spec.SSHCIDRs, []string{"2001:db8::/64", "203.0.113.0/24"}) {
		t.Fatalf("unexpected preview spec: %+v", got.Spec)
	}

	noZoneArgs := `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`
	noZonePreview := requireResult(t, callTool(t, plugin, "preview_ensure_network", noZoneArgs, "", nil, nil))
	var noZone struct {
		Lines []struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(noZonePreview, &noZone); err != nil {
		t.Fatal(err)
	}
	if len(noZone.Lines) != 3 || noZone.Lines[0].ZH != "cn-beijing · ecs.g3i.large" || noZone.Lines[0].EN != "cn-beijing · ecs.g3i.large" ||
		!strings.Contains(noZone.Lines[2].ZH, "专有网络（VPC）") || !strings.Contains(noZone.Lines[2].EN, "VPC") {
		t.Fatalf("unexpected no-zone preview lines: %+v", noZone.Lines)
	}
	if len(actions) != 0 {
		t.Fatalf("preview_ensure_network called upstream: %v", actions)
	}

	for _, tc := range []struct {
		name, args, field, wantText string
	}{
		{"missing sshCidrs", `{"region":"cn-beijing","instanceType":"ecs.g3i.large"}`, "sshCidrs", "缺少 sshCidrs"},
		{"split coverage", `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["0.0.0.0/1","128.0.0.0/1"]}`, "sshCidrs", "拒绝对全网开放"},
		{"missing region", `{"instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`, "region", "region"},
		{"missing instanceType", `{"region":"cn-beijing","sshCidrs":["203.0.113.10/32"]}`, "instanceType", "instanceType"},
	} {
		t.Run("preview "+tc.name, func(t *testing.T) {
			reply := callTool(t, plugin, "preview_ensure_network", tc.args, "", nil, nil)
			if !reply.IsError || reply.Code() != "mcp_input_invalid" {
				t.Fatalf("expected mcp_input_invalid, got %s", reply.Content)
			}
			var detail struct{ Code, Field string }
			if err := json.Unmarshal(reply.Content, &detail); err != nil {
				t.Fatal(err)
			}
			if detail.Field != tc.field || !strings.Contains(replyText(t, reply), tc.wantText) {
				t.Fatalf("unexpected input error %s (%s)", reply.Content, replyText(t, reply))
			}
			if len(actions) != 0 {
				t.Fatalf("invalid preview called upstream: %v", actions)
			}
		})
	}

	for _, tc := range []struct{ name, args string }{
		{"sshCidrs", `{"region":"cn-beijing","zone":"cn-beijing-a","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`},
		{"region", `{"region":"cn-shanghai","zone":"cn-beijing-a","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/24","2001:DB8::1/64"]}`},
		{"zone", `{"region":"cn-beijing","zone":"cn-beijing-b","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/24","2001:DB8::1/64"]}`},
		{"instanceType", `{"region":"cn-beijing","zone":"cn-beijing-a","instanceType":"ecs.g3i.xlarge","sshCidrs":["203.0.113.10/24","2001:DB8::1/64"]}`},
	} {
		t.Run("stale "+tc.name, func(t *testing.T) {
			reply := callTool(t, plugin, "ensure_network", tc.args, "oc_stale", preview, nil)
			requireCode(t, reply, "ops_preview_stale")
			if len(actions) != 0 {
				t.Fatalf("stale preview made upstream calls: %v", actions)
			}
		})
	}

	t.Run("explicit null preview", func(t *testing.T) {
		reply := callTool(t, plugin, "ensure_network", args, "oc_null_preview", json.RawMessage("null"), nil)
		requireCode(t, reply, "mcp_input_invalid")
		if len(actions) != 0 {
			t.Fatalf("explicit null preview made upstream calls: %v", actions)
		}
	})

	requireResult(t, callTool(t, plugin, "ensure_network", args, "oc_network_ok", preview, nil))
	if want := []string{"DescribeSubnets", "CreateSecurityGroup", "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupIngress"}; !slices.Equal(actions, want) {
		t.Fatalf("unexpected VPC call sequence %v, want %v", actions, want)
	}
	if want := []string{"2001:db8::/64", "203.0.113.0/24"}; !slices.Equal(cidrs, want) {
		t.Fatalf("AuthorizeSecurityGroupIngress CidrIp = %v, want %v", cidrs, want)
	}
}

func TestCleanupNetworkUsesUncancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var actions []string
	var deleteContextErr error
	var deleteHasDeadline bool
	ingressCalls := 0
	plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		body := ""
		switch action {
		case "DescribeSubnets":
			body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
		case "CreateSecurityGroup":
			body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
		case "AuthorizeSecurityGroupIngress":
			ingressCalls++
			if ingressCalls == 2 {
				cancel()
				return nil, req.Context().Err()
			}
			body = `{"Result":{}}`
		case "DeleteSecurityGroup":
			deleteContextErr = req.Context().Err()
			_, deleteHasDeadline = req.Context().Deadline()
			body = `{"Result":{}}`
		default:
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      "ensure_network",
			"arguments": json.RawMessage(`{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/24","198.51.100.7/32"]}`),
			"_meta": map[string]any{
				server.MetaCallID: "oc_cleanup",
				server.MetaCredentials: map[string]string{
					"access_key_id":     "fixture-ak",
					"access_key_secret": "fixture-sk",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var response struct{ Result toolReply }
	if err := json.Unmarshal(plugin.Handle(ctx, request), &response); err != nil {
		t.Fatal(err)
	}
	requireCode(t, response.Result, "ops_outcome_unknown")
	if want := []string{"DescribeSubnets", "CreateSecurityGroup", "AuthorizeSecurityGroupIngress", "AuthorizeSecurityGroupIngress", "DeleteSecurityGroup"}; !slices.Equal(actions, want) {
		t.Fatalf("unexpected cleanup call sequence %v, want %v", actions, want)
	}
	if deleteContextErr != nil || !deleteHasDeadline {
		t.Fatalf("cleanup context was not uncancelled with a timeout: err=%v deadline=%v", deleteContextErr, deleteHasDeadline)
	}
}

func TestReconcileEnsureNetworkUnknown(t *testing.T) {
	var actions []string
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		if err := req.ParseForm(); err != nil {
			return nil, err
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		if action != "DescribeSecurityGroups" {
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		if req.PostForm.Get("TagFilters.1.Key") != "kite-call" ||
			req.PostForm.Get("TagFilters.1.Values.1") != "oc_network_unknown" ||
			!strings.Contains(req.Header.Get("Authorization"), "/cn-beijing/vpc/request") {
			return nil, errors.New("network readback used the wrong tag or region")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(
			`{"Result":{"SecurityGroups":[{"SecurityGroupId":"sg-readback","VpcId":"vpc-readback"}]}}`,
		))}, nil
	})
	reconcile := map[string]any{
		"callId": "oc_network_unknown", "tool": "ensure_network", "status": "unknown",
		"arguments": json.RawMessage(`{"region":"cn-beijing","instanceType":"ecs.fixture"}`),
	}
	raw := requireResult(t, callTool(t, plugin, "reconcile", "", "oc_network_unknown", nil, reconcile))
	contains(t, raw, `"status":"unknown"`)
	if len(actions) != 0 {
		t.Fatalf("ensure_network reconcile made upstream calls: %v", actions)
	}
}

func TestEnsureNetworkCleanupBudget(t *testing.T) {
	t.Run("short deadline is not shortened", func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		parentDeadline, ok := parent.Deadline()
		if !ok {
			t.Fatal("parent context has no deadline")
		}
		var deadlines []time.Time
		plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
			deadline, hasDeadline := req.Context().Deadline()
			if !hasDeadline {
				t.Error("upstream request context has no deadline")
			}
			deadlines = append(deadlines, deadline)
			action := req.URL.Query().Get("Action")
			body := ""
			switch action {
			case "DescribeSubnets":
				body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
			case "CreateSecurityGroup":
				body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
			case "AuthorizeSecurityGroupIngress":
				body = `{"Result":{}}`
			default:
				return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		args := `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`
		requireResult(t, callToolWithContext(t, plugin, parent, "ensure_network", args, "oc_short_deadline"))
		if len(deadlines) == 0 {
			t.Fatal("no upstream requests observed")
		}
		for _, deadline := range deadlines {
			if diff := deadline.Sub(parentDeadline); diff < -100*time.Millisecond || diff > 100*time.Millisecond {
				t.Fatalf("short deadline changed by %s: request deadline %s, parent %s", diff, deadline, parentDeadline)
			}
		}
	})

	t.Run("25s deadline leaves cleanup budget", func(t *testing.T) {
		parent, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		defer cancel()
		parentDeadline, ok := parent.Deadline()
		if !ok {
			t.Fatal("parent context has no deadline")
		}
		var deadlines []time.Time
		plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
			deadline, hasDeadline := req.Context().Deadline()
			if !hasDeadline {
				t.Error("upstream request context has no deadline")
			}
			deadlines = append(deadlines, deadline)
			action := req.URL.Query().Get("Action")
			body := ""
			switch action {
			case "DescribeSubnets":
				body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
			case "CreateSecurityGroup":
				body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
			case "AuthorizeSecurityGroupIngress":
				body = `{"Result":{}}`
			default:
				return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		args := `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`
		requireResult(t, callToolWithContext(t, plugin, parent, "ensure_network", args, "oc_budget"))
		if len(deadlines) == 0 {
			t.Fatal("no upstream requests observed")
		}
		for _, deadline := range deadlines {
			if diff := deadline.Sub(parentDeadline); diff < -10*time.Second-100*time.Millisecond || diff > -10*time.Second+100*time.Millisecond {
				t.Fatalf("request deadline is %s from parent deadline, want about -10s (request %s, parent %s)", diff, deadline, parentDeadline)
			}
		}
	})

	t.Run("timeout failure cleans up before parent deadline", func(t *testing.T) {
		const workTimeout = 250 * time.Millisecond
		parent, cancel := context.WithTimeout(t.Context(), 10*time.Second+workTimeout)
		defer cancel()
		parentDeadline, ok := parent.Deadline()
		if !ok {
			t.Fatal("parent context has no deadline")
		}
		var actions []string
		var workDeadline time.Time
		var cleanupFinished time.Time
		var cleanupErr error
		var cleanupHasDeadline bool
		plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
			if err := req.ParseForm(); err != nil {
				return nil, err
			}
			action := req.URL.Query().Get("Action")
			actions = append(actions, action)
			body := ""
			switch action {
			case "DescribeSubnets":
				body = `{"Result":{"Subnets":[{"SubnetId":"subnet-fixture","VpcId":"vpc-fixture","ZoneId":"cn-beijing-a","IsDefault":true}]}}`
			case "CreateSecurityGroup":
				body = `{"Result":{"SecurityGroupId":"sg-fixture"}}`
			case "AuthorizeSecurityGroupIngress":
				workDeadline, _ = req.Context().Deadline()
				<-req.Context().Done()
				return nil, req.Context().Err()
			case "DeleteSecurityGroup":
				cleanupErr = req.Context().Err()
				_, cleanupHasDeadline = req.Context().Deadline()
				cleanupFinished = time.Now()
				body = `{"Result":{}}`
			default:
				return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		args := `{"region":"cn-beijing","instanceType":"ecs.g3i.large","sshCidrs":["203.0.113.10/32"]}`
		requireCode(t, callToolWithContext(t, plugin, parent, "ensure_network", args, "oc_timeout_cleanup"), "ops_outcome_unknown")
		if want := []string{"DescribeSubnets", "CreateSecurityGroup", "AuthorizeSecurityGroupIngress", "DeleteSecurityGroup"}; !slices.Equal(actions, want) {
			t.Fatalf("unexpected cleanup call sequence %v, want %v", actions, want)
		}
		if diff := parentDeadline.Sub(workDeadline); diff < 10*time.Second-100*time.Millisecond || diff > 10*time.Second+100*time.Millisecond {
			t.Fatalf("work deadline is %s before parent deadline, want about 10s (work %s, parent %s)", diff, workDeadline, parentDeadline)
		}
		if cleanupErr != nil || !cleanupHasDeadline {
			t.Fatalf("cleanup context was not uncancelled with a timeout: err=%v deadline=%v", cleanupErr, cleanupHasDeadline)
		}
		if cleanupFinished.IsZero() || !cleanupFinished.Before(parentDeadline) {
			t.Fatalf("cleanup finished at %s, parent deadline %s", cleanupFinished, parentDeadline)
		}
		if parent.Err() != nil {
			t.Fatalf("parent context expired at cleanup: %v", parent.Err())
		}
	})
}

func callToolWithContext(t *testing.T, plugin *server.Server, ctx context.Context, tool, args, callID string) toolReply {
	t.Helper()
	if args == "" {
		args = "{}"
	}
	request, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name":      tool,
			"arguments": json.RawMessage(args),
			"_meta": map[string]any{
				server.MetaCallID: callID,
				server.MetaCredentials: map[string]string{
					"access_key_id":     "fixture-ak",
					"access_key_secret": "fixture-sk",
				},
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	raw := plugin.Handle(ctx, request)
	var response struct {
		Result toolReply       `json:"result"`
		Error  json.RawMessage `json:"error"`
	}
	if err := json.Unmarshal(raw, &response); err != nil || response.Error != nil || response.Result.Content == nil {
		t.Fatalf("invalid MCP response for %s: %s", tool, raw)
	}
	response.Result.Raw = raw
	return response.Result
}

func TestReconcileStartServerDefaultsRegion(t *testing.T) {
	var actions []string
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.ParseForm() != nil {
			return nil, errors.New("wrong ECS transport")
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		if action != "DescribeInstances" {
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		if req.PostForm.Get("InstanceIds.1") != "i-fixture" || !strings.Contains(req.Header.Get("Authorization"), "/cn-beijing/ecs/request") {
			return nil, errors.New("queried the wrong instance or region")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"Result":{"Instances":[{"InstanceId":"i-fixture","InstanceName":"fixture","InstanceTypeId":"ecs.fixture","Status":"Running"}]}}`))}, nil
	})
	reconcile := map[string]any{
		"callId": "oc_start_default_region", "tool": "start_server", "status": "unknown",
		"arguments": json.RawMessage(`{"instanceId":"i-fixture"}`),
	}
	raw := requireResult(t, callTool(t, plugin, "reconcile", "", "oc_start_default_region", nil, reconcile))
	contains(t, raw, `"status":"succeeded"`)
	if want := []string{"DescribeInstances"}; !slices.Equal(actions, want) {
		t.Fatalf("unexpected reconcile sequence %v, want %v", actions, want)
	}
}

func TestPreviewStopServer(t *testing.T) {
	var actions []string
	plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodPost || req.ParseForm() != nil {
			return nil, errors.New("wrong ECS transport")
		}
		action := req.URL.Query().Get("Action")
		actions = append(actions, action)
		if action != "DescribeInstances" {
			return nil, fmt.Errorf("unexpected Volcano Engine action %s", action)
		}
		if req.PostForm.Get("InstanceIds.1") != "i-fixture" || !strings.Contains(req.Header.Get("Authorization"), "/cn-beijing/ecs/request") {
			return nil, errors.New("queried the wrong instance or region")
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"Result":{"Instances":[{"InstanceId":"i-fixture","InstanceName":"fixture","InstanceTypeId":"ecs.fixture","Status":"Running"}]}}`))}, nil
	})
	raw := requireResult(t, callTool(t, plugin, "preview_stop_server", `{"region":"cn-beijing","instanceId":"i-fixture"}`, "", nil, nil))
	contains(t, raw, `"zh":"停止服务器"`)
	contains(t, raw, `"en":"Stop server"`)
	contains(t, raw, `"zh":"fixture · ecs.fixture · cn-beijing"`)
	contains(t, raw, `"en":"fixture · ecs.fixture · cn-beijing"`)
	for _, forbidden := range []string{"StopInstance", "StoppedMode", "KeepCharging", "StopCharging", "; Check"} {
		if strings.Contains(string(raw), forbidden) {
			t.Errorf("preview_stop_server contains forbidden text %q: %s", forbidden, raw)
		}
	}
	var preview struct {
		Lines []struct {
			ZH string `json:"zh"`
			EN string `json:"en"`
		} `json:"lines"`
	}
	if err := json.Unmarshal(raw, &preview); err != nil {
		t.Fatal(err)
	}
	if len(preview.Lines) != 4 {
		t.Fatalf("preview_stop_server lines = %d, want 4: %s", len(preview.Lines), raw)
	}
	for _, tc := range []struct {
		index  int
		zh, en []string
	}{
		{1, []string{"实际进入普通停机还是节省停机", "实例的计费方式、配置和账号在控制台的停机设置："}, []string{"Whether normal stop or economical stop applies", "instance's billing type, configuration and your console stop settings:"}},
		{2, []string{"普通停机：实例及相关资源继续计费，费用与停机前一致。", "节省停机（仅部分未挂载本地盘的按量计费等实例支持）", "vCPU、GPU、内存停止计费", "云盘、镜像、公网 IP/EIP 和固定带宽继续计费。"}, []string{"Normal stop: the instance and its associated resources continue to be billed at the same rate.", "Economical stop (only for eligible instances such as pay-as-you-go instances without local volumes)", "vCPU, GPU and memory stop being billed", "volumes, images, public IP/EIP and fixed bandwidth continue to be billed."}},
		{3, []string{"包年包月实例停机后不影响到期时间。", "最终费用以火山引擎页面为准。"}, []string{"Stopping a subscription instance does not affect its expiry date.", "Check the price in Volcano Engine."}},
	} {
		for _, fragment := range tc.zh {
			if !strings.Contains(preview.Lines[tc.index].ZH, fragment) {
				t.Errorf("preview line %d zh = %q, missing %q", tc.index, preview.Lines[tc.index].ZH, fragment)
			}
		}
		for _, fragment := range tc.en {
			if !strings.Contains(preview.Lines[tc.index].EN, fragment) {
				t.Errorf("preview line %d en = %q, missing %q", tc.index, preview.Lines[tc.index].EN, fragment)
			}
		}
	}
	if want := []string{"DescribeInstances"}; !slices.Equal(actions, want) {
		t.Fatalf("preview_stop_server called %v, want %v", actions, want)
	}
}
