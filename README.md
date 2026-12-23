# Kite plugin for Volcano Engine

[简体中文](README.zh-CN.md)

Volcano Engine operations for Kite. View the account, billing, cloud
instances, disks, snapshots and networks. Manage supported ECS and VPC
operations, including starting, stopping and releasing instances and preparing
their networks. Kite handles approvals for these operations.

## Connect a Volcano Engine account

In Kite, install the plugin and enter the AccessKey ID and AccessKey Secret of a
dedicated IAM sub-user, not of your main account. "View the guide" on that page
walks you through it. Grant both system policies at once:

| Policy | Used for |
| --- | --- |
| `ECSFullAccess` | Instances, disks, snapshots and networks |
| `BillingCenterReadOnlyAccess` | Balance and bills |

Volcano Engine requests are signed with the key, so Kite hands it to the plugin
for each call.

## Build and package

Use Go 1.26.12, Make, jq and zip. Run `make build` before `go test ./...`
so the contract suite can start the stdio executable. Run `make package`
to build Linux, macOS and Windows ZIPs for amd64 and arm64. The `any`
ZIP contains the package metadata without the executable.

## Icon

Version 1.0.0 uses Kite's default initial. The vendor's public brand
guidelines could not be verified during the offline build.
