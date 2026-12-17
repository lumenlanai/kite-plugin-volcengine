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
	}{
		{"cancel ListProjects pagination", "ListProjects", nil, 1},
		{"cancel DescribeInstances pagination", "DescribeInstances", nil, 1},
		{"ListProjects request timeout", "ListProjects", context.DeadlineExceeded, 2},
		{"DescribeInstances request timeout", "DescribeInstances", os.ErrDeadlineExceeded, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := time.Now()
			var pages int
			plugin, err := newPlugin(func(req *http.Request) (*http.Response, error) {
				deadline, ok := req.Context().Deadline()
				const budget = 28 * time.Second
				if !ok || deadline.Before(started.Add(budget)) || deadline.After(time.Now().Add(budget)) {
					t.Errorf("expected a %s call budget, got deadline %v", budget, deadline)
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
				"name":"list_resources","arguments":{"kind":"server","region":"cn-beijing"},
				"_meta":{%q:{"access_key_id":"fixture-ak","access_key_secret":"fixture-sk"}}
			}}`
			request := []byte(fmt.Sprintf(requestJSON, server.MetaCredentials))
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
			requests := map[string]int{}
			plugin := newFixturePlugin(t, func(req *http.Request) (*http.Response, error) {
				query := req.URL.Query()
				auth := req.Header.Get("Authorization")
				action := query.Get("Action")
				status, body := http.StatusOK, ""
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
		case "DescribeSecurityGroups":
			if req.PostForm.Get("TagFilters.1.Key") != "kite-call" || req.PostForm.Get("TagFilters.1.Values.1") != "oc_network" ||
				!strings.Contains(req.Header.Get("Authorization"), "/cn-beijing/vpc/request") {
				return nil, errors.New("network readback used the wrong tag or region")
			}
			body = `{"Result":{"SecurityGroups":[{"SecurityGroupId":"sg-readback","VpcId":"vpc-readback"}]}}`
		case "StartInstance", "StopInstance":
			if req.PostForm.Get("InstanceId") != "i-fixture" {
				return nil, errors.New("transition targeted the wrong instance")
			}
			if action == "StopInstance" {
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
	contains(t, preview, "fixture · ecs.fixture · cn-beijing")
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
	contains(t, networkReceipt, `"status":"succeeded"`)
	contains(t, networkReceipt, `"SecurityGroupID":"sg-readback"`)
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
	if !slices.Equal(actions, []string{"DescribeInstances", "StartInstance", "StopInstance", "DescribeInstances", "DescribeSecurityGroups", "DescribeInstances"}) {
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
