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
- 按地域查看：`list_resources` 带 `kind:"region"` 列出可查地域；带 `region` 只读这一个地域，续页时 `region` 与 `cursor` 一起传。
- 准备网络：`ensure_network` 必须提供 `sshCidrs`，写明允许 SSH 登录的具体 IPv4/IPv6 来源网段，例如 `["203.0.113.10/32"]`。不能留空，也不能使用 `0.0.0.0/0`、`::/0` 或其他组合后覆盖整个 IPv4/IPv6 地址空间的网段；传入非法或全网 CIDR 会被拒绝。确认卡会展示放开 22 端口的来源网段，并提示：若目标地域或可用区没有默认子网，可能新建专有网络（VPC）和子网；该操作还会新建安全组并添加 SSH 22 端口入站放行规则。
- 启动服务器：`start_server` 在智能体与运维应用触发时需用户确认，启动后可能产生费用，金额以火山引擎页面为准。
- 停止服务器：`stop_server` 按资源操作执行，可能产生确认卡。实际进入普通停机还是节省停机，取决于实例的计费方式、配置和账号在控制台的停机设置：普通停机时实例及相关资源继续计费，费用与停机前一致；节省停机（仅部分未挂载本地盘的按量计费等实例支持）时 vCPU、GPU、内存停止计费，但云盘、镜像、公网 IP/EIP 和固定带宽继续计费。包年包月实例停机后不影响到期时间。确认卡会列出这些说明，最终费用以火山引擎页面为准。
- 释放服务器：`release_server` 删除前先通过预览列出随删资源与继续计费但保留的资源；先看预览并按用户确认执行。

## English

- Read-only checks: `get_account` reads the account, `get_billing` reads balance and costs, `list_resources` lists servers, disks, snapshots and network resources, and `list_network` lists VPCs, subnets and security groups.
- By region: `list_resources` with `kind:"region"` lists the regions you can read; with `region` it reads only that one. Pass `region` together with `cursor` for the next page.
- Prepare the network: `ensure_network` requires `sshCidrs` with concrete IPv4/IPv6 source ranges allowed to SSH, for example `["203.0.113.10/32"]`. Empty input is rejected, and `0.0.0.0/0`, `::/0` or any combination covering the entire IPv4/IPv6 address space is refused. The confirmation card shows the source ranges allowed to reach port 22 and notes that if the target region or zone has no default subnet, the operation may create a VPC and subnet; it also creates a security group and adds inbound SSH port 22 rules.
- Start a server: `start_server` requires user confirmation when triggered from an agent or the Ops app; starting the server may incur charges; check the price in Volcano Engine.
- Stop a server: `stop_server` runs as a resource action and may show a confirmation card. Whether normal stop or economical stop applies depends on the instance's billing type, configuration and your console stop settings: with normal stop, the instance and its associated resources continue to be billed at the same rate; with economical stop (only for eligible instances such as pay-as-you-go instances without local volumes), vCPU, GPU and memory stop being billed, while volumes, images, public IP/EIP and fixed bandwidth continue to be billed. Stopping a subscription instance does not affect its expiry date. The confirmation card lists these notes; final charges are as shown in Volcano Engine.
- Release a server: `release_server` previews the resources deleted along with the server and the billed resources kept before deletion; review the preview and follow the user's confirmation.
