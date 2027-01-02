package volcengine

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const volcPageSize = 50

// regionReadTimeout ends a one-region read inside the plugin, before the caller's own limit does.
const regionReadTimeout = 12 * time.Second

type volcResourceScope struct{ kind, region, project string }

type volcResourcePage struct {
	rows  []OpsResource
	next  string
	total int
}

type volcResourceCursor struct {
	Scope int
	Token string
	Skip  int
	Total int
}

func (c volcResourceCursor) encode() string {
	data, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(data)
}

func (v volcengine) resources(ctx context.Context, cred *OpsCredential, in cloudArgs) (json.RawMessage, error) {
	if in.Region != "" && !slices.Contains(v.entry.Regions, in.Region) {
		return nil, &InputFieldError{Field: "region"}
	}
	if in.Kind == "region" {
		return json.Marshal(OpsResources{Status: "ok", Rows: []OpsResource{}, FetchedAt: time.Now().UTC().Format(time.RFC3339),
			Regions: volcRegions(v.entry.Regions...)})
	}
	if in.Region != "" {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, regionReadTimeout)
		defer cancel()
	}
	kinds := []string{"server", "disk", "snapshot"}
	if in.Kind != "" {
		if !slices.Contains(kinds, in.Kind) {
			return v.legacyNetworkResources(ctx, cred, in)
		}
		kinds = []string{in.Kind}
	}
	regions := v.entry.Regions
	view := OpsResources{Status: "ok", Rows: []OpsResource{}, FetchedAt: time.Now().UTC().Format(time.RFC3339)}
	if in.Region != "" {
		regions = []string{in.Region}
		view.Regions = volcRegions(in.Region)
	}
	projects, err := v.volcProjects(ctx, cred)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if paginationInterrupted(err) || stopsRegionRead(&view, err) {
			return nil, err
		}
		view.Status = "unreachable"
		for _, kind := range kinds {
			view.Kinds = append(view.Kinds, OpsKindCount{Kind: kind, Status: "unreachable"})
		}
		return json.Marshal(view)
	}

	var scopes []volcResourceScope
	for _, kind := range kinds {
		for _, region := range regions {
			for _, project := range projects {
				scopes = append(scopes, volcResourceScope{kind, region, project})
			}
		}
	}
	if in.Cursor != "" {
		var cursor volcResourceCursor
		data, err := base64.RawURLEncoding.DecodeString(in.Cursor)
		if err != nil || json.Unmarshal(data, &cursor) != nil || cursor.Scope < 0 || cursor.Scope >= len(scopes) ||
			cursor.Skip < 0 || cursor.Skip >= volcPageSize || cursor.Total < 0 {
			return nil, ErrInput
		}
		view.Total = cursor.Total
		if err := v.continueVolcResources(ctx, cred, &view, scopes, cursor); err != nil {
			return nil, err
		}
		return json.Marshal(view)
	}

	// Fetch only the first page of disk and snapshot rows. ECS exposes a continuation
	// token instead of a total, so count its remaining pages without retaining them.
	pages := make([]volcResourcePage, len(scopes))
	failures := make([]error, len(scopes))
	var reads sync.WaitGroup
	slots := make(chan struct{}, 8)
schedule:
	for i, scope := range scopes {
		select {
		case <-ctx.Done():
			break schedule
		case slots <- struct{}{}:
		}
		reads.Go(func() {
			defer func() { <-slots }()
			pages[i], failures[i] = v.countVolcScope(ctx, cred, scope)
		})
	}
	reads.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	for _, kind := range kinds {
		count := 0
		status := "ok"
		for i, scope := range scopes {
			if scope.kind != kind {
				continue
			}
			if failures[i] == nil {
				count += pages[i].total
				continue
			}
			if paginationInterrupted(failures[i]) || stopsRegionRead(&view, failures[i]) {
				return nil, failures[i]
			}
			var upstream *UpstreamError
			if kind == "snapshot" && errors.As(failures[i], &upstream) && upstream.VendorCode == "SnapshotServiceNonactivated" {
				if status == "ok" {
					status = "not_activated"
				}
			} else {
				status = "unreachable"
			}
		}
		kindCount := OpsKindCount{Kind: kind, Status: status}
		if status == "ok" {
			kindCount.Count = &count
			view.Total += count
		}
		view.Kinds = append(view.Kinds, kindCount)
	}
	if slices.ContainsFunc(view.Kinds, func(kind OpsKindCount) bool { return kind.Status == "unreachable" }) {
		view.Status = "unreachable"
	}
	for i, page := range pages {
		if view.Next != "" {
			break
		}
		cursor := volcResourceCursor{Scope: i, Total: view.Total}
		appendVolcPage(&view, cursor, page)
	}
	return json.Marshal(view)
}

func appendVolcPage(view *OpsResources, cursor volcResourceCursor, page volcResourcePage) {
	if cursor.Skip < len(page.rows) {
		end := min(len(page.rows), cursor.Skip+volcPageSize-len(view.Rows))
		view.Rows = append(view.Rows, page.rows[cursor.Skip:end]...)
		if end < len(page.rows) {
			cursor.Skip = end
			view.Next = cursor.encode()
			return
		}
	}
	if page.next != "" {
		cursor.Skip, cursor.Token = 0, page.next
		view.Next = cursor.encode()
	}
}

// noteVolcKind records a kind this page of a one-region read queried; the worst status wins.
func noteVolcKind(view *OpsResources, kind, status string) {
	i := slices.IndexFunc(view.Kinds, func(k OpsKindCount) bool { return k.Kind == kind })
	if i < 0 {
		view.Kinds = append(view.Kinds, OpsKindCount{Kind: kind, Status: status})
	} else if status == "unreachable" || view.Kinds[i].Status == "ok" {
		view.Kinds[i].Status = status
	}
}

// stopsRegionRead reports a failure a one-region read returns as is, so the caller does not go on to other regions.
func stopsRegionRead(view *OpsResources, err error) bool {
	return false && view.Regions != nil && failureCode(err) == "credential_rejected"
}

func paginationInterrupted(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (v volcengine) continueVolcResources(ctx context.Context, cred *OpsCredential, view *OpsResources, scopes []volcResourceScope, cursor volcResourceCursor) error {
	for cursor.Scope < len(scopes) && view.Next == "" {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := v.readVolcResourcePage(ctx, cred, scopes[cursor.Scope], cursor.Token)
		status := "ok"
		if err != nil {
			if paginationInterrupted(err) || stopsRegionRead(view, err) {
				return err
			}
			var upstream *UpstreamError
			if scopes[cursor.Scope].kind != "snapshot" || !errors.As(err, &upstream) || upstream.VendorCode != "SnapshotServiceNonactivated" {
				view.Status, status = "unreachable", "unreachable"
			} else {
				status = "not_activated"
			}
		} else {
			appendVolcPage(view, cursor, page)
		}
		if view.Regions != nil {
			noteVolcKind(view, scopes[cursor.Scope].kind, status)
		}
		cursor.Scope++
		cursor.Token, cursor.Skip = "", 0
	}
	return ctx.Err()
}

func (v volcengine) countVolcScope(ctx context.Context, cred *OpsCredential, scope volcResourceScope) (volcResourcePage, error) {
	if err := ctx.Err(); err != nil {
		return volcResourcePage{}, err
	}
	first, err := v.readVolcResourcePage(ctx, cred, scope, "")
	if err != nil || scope.kind != "server" {
		return first, err
	}
	seen := map[string]bool{}
	for token := first.next; token != ""; {
		if err := ctx.Err(); err != nil {
			return first, err
		}
		if seen[token] {
			return first, errBadReply
		}
		seen[token] = true
		page, err := v.readVolcResourcePage(ctx, cred, scope, token)
		if err != nil {
			return first, err
		}
		first.total += page.total
		token = page.next
	}
	return first, nil
}

func (v volcengine) readVolcResourcePage(ctx context.Context, cred *OpsCredential, scope volcResourceScope, token string) (volcResourcePage, error) {
	var page volcResourcePage
	params := url.Values{"ProjectName": {scope.project}}
	if scope.kind == "server" {
		params.Set("MaxResults", strconv.Itoa(volcPageSize))
		if token != "" {
			params.Set("NextToken", token)
		}
		var result struct {
			Instances json.RawMessage
			NextToken string
		}
		if err := v.rpc(ctx, cred, "ecs", scope.region, "DescribeInstances", params, &result); err != nil {
			return page, err
		}
		var rows []volcInstance
		if json.Unmarshal(result.Instances, &rows) != nil || token != "" && result.NextToken == token ||
			len(rows) == 0 && result.NextToken != "" {
			return page, errBadReply
		}
		for _, row := range rows {
			managed := slices.ContainsFunc(row.Tags, func(tag struct{ Key, Value string }) bool { return tag.Key == "kite-call" && tag.Value != "" })
			page.rows = append(page.rows, OpsResource{ID: row.InstanceId, Name: row.InstanceName, Kind: "server", Detail: row.InstanceTypeId,
				Region: scope.region, State: strings.ToLower(row.Status), KiteManaged: managed,
				PublicAddresses: opsPublicAddresses(nil, row.EipAddress.IpAddress), Actions: []string{"start", "stop", "release"}})
		}
		page.next, page.total = result.NextToken, len(page.rows)
		return page, nil
	}

	number, err := nextPage(token)
	if err != nil {
		return page, err
	}
	params.Set("PageNumber", strconv.Itoa(number))
	params.Set("PageSize", strconv.Itoa(volcPageSize))
	type storageRow struct{ VolumeId, VolumeName, SnapshotId, SnapshotName, Status string }
	var result struct {
		TotalCount         *int
		Volumes, Snapshots []storageRow
	}
	action := "DescribeVolumes"
	if scope.kind == "snapshot" {
		action = "DescribeSnapshots"
	}
	if err := v.rpc(ctx, cred, "storage_ebs", scope.region, action, params, &result); err != nil {
		return page, err
	}
	if result.TotalCount == nil || *result.TotalCount < 0 {
		return page, errBadReply
	}
	rows := result.Volumes
	if scope.kind == "snapshot" {
		rows = result.Snapshots
	}
	for _, row := range rows {
		id, name := row.VolumeId, row.VolumeName
		if scope.kind == "snapshot" {
			id, name = row.SnapshotId, row.SnapshotName
		}
		page.rows = append(page.rows, OpsResource{ID: id, Name: name, Kind: scope.kind, State: row.Status, Region: scope.region, Actions: []string{}})
	}
	page.total = *result.TotalCount
	if number*volcPageSize < page.total {
		page.next = strconv.Itoa(number + 1)
	}
	return page, nil
}

func (v volcengine) volcProjects(ctx context.Context, cred *OpsCredential) ([]string, error) {
	var projects []string
	for offset := 0; ; {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var result struct {
			Total    *int
			Projects []struct{ ProjectName string }
		}
		params := url.Values{"Limit": {"50"}, "Offset": {strconv.Itoa(offset)}}
		if err := v.rpc(ctx, cred, "iam", "cn-north-1", "ListProjects", params, &result); err != nil {
			return nil, err
		}
		offset += len(result.Projects)
		if result.Total == nil || *result.Total < offset || len(result.Projects) == 0 && offset != *result.Total {
			return nil, errBadReply
		}
		for _, project := range result.Projects {
			if project.ProjectName == "" {
				return nil, errBadReply
			}
			projects = append(projects, project.ProjectName)
		}
		if offset == *result.Total {
			slices.Sort(projects)
			return slices.Compact(projects), nil
		}
	}
}
