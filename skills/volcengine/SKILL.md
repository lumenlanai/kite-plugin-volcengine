---
name: volcengine
description: Manage Volcano Engine servers, networks and billing through the Volcano Engine plugin.
---

# Volcano Engine / 火山引擎

Full tool names use the single `volcengine_` prefix: `volcengine_get_account`,
`volcengine_get_billing`, `volcengine_list_resources`,
`volcengine_list_network`, `volcengine_ensure_network`,
`volcengine_start_server`, `volcengine_stop_server` and
`volcengine_release_server`. The short names below are for readability; call the
full names shown in the current tool list.

下文使用短名（如 `ensure_network`）；调用时以当前工具列表显示的全名为准。

## 中文

- 只读检查：`get_account` 查看账号，`get_billing` 查看余额与费用，`list_resources` 查看服务器、云盘、快照和网络资源，`list_network` 查看 VPC、子网与安全组。
- 准备网络：`ensure_network` 必须提供 `sshCidrs`，写明允许 SSH 登录的具体 IPv4/IPv6 来源网段，例如 `["203.0.113.10/32"]`。不能留空，也不能使用 `0.0.0.0/0`、`::/0` 或其他组合后覆盖整个 IPv4/IPv6 地址空间的网段；传入非法或全网 CIDR 会被拒绝。确认卡会展示放开 22 端口的来源网段。
- 启动服务器：`start_server` 在智能体与运维应用触发时需用户确认，开机费用以火山引擎页面为准。
- 停止服务器：`stop_server` 按资源操作执行，可能产生确认卡。
- 释放服务器：`release_server` 删除前先通过预览列出随删资源与继续计费但保留的资源；先看预览并按用户确认执行。

## English

- Read-only checks: `get_account` reads the account, `get_billing` reads balance and costs, `list_resources` lists servers, disks, snapshots and network resources, and `list_network` lists VPCs, subnets and security groups.
- Prepare the network: `ensure_network` requires `sshCidrs` with concrete IPv4/IPv6 source ranges allowed to SSH, for example `["203.0.113.10/32"]`. Empty input is rejected, and `0.0.0.0/0`, `::/0` or any combination covering the entire IPv4/IPv6 address space is refused. The confirmation card shows the source ranges allowed to reach port 22.
- Start a server: `start_server` requires user confirmation when triggered from an agent or the Ops app; the startup cost is as shown on the Volcano Engine page.
- Stop a server: `stop_server` runs as a resource action and may show a confirmation card.
- Release a server: `release_server` previews the resources deleted along with the server and the billed resources kept before deletion; review the preview and follow the user's confirmation.
