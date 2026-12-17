# Kite plugin for Volcano Engine

[简体中文](README.zh-CN.md)

Volcano Engine operations for Kite. View the account, billing, cloud
instances, disks, snapshots and networks. Manage supported ECS and VPC
operations, including starting, stopping and releasing instances and preparing
their networks. Kite handles approvals for these operations.

## Credentials

Use a dedicated IAM sub-account with an AccessKey ID and AccessKey Secret.
Grant permissions for the tools you will use. The catalog lists
`BillingCenterReadOnlyAccess` for billing and `ECSFullAccess` for ECS.
Resource and network operations can also require permission to list projects,
read EBS disks or snapshots, and manage VPC resources.

Bind the credentials in Kite. The host supplies the two fields to the stdio
process for each call through MCP metadata.

## Build and package

Use Go 1.26.12, Make, jq and zip. Run `make build` before `go test ./...`
so the contract suite can start the stdio executable. Run `make package`
to build Linux, macOS and Windows ZIPs for amd64 and arm64. The `any`
ZIP contains the package metadata without the executable.

## Icon

Version 1.0.0 uses Kite's default initial. The vendor's public brand
guidelines could not be verified during the offline build.
