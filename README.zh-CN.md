# 云鸢火山引擎插件

[English](README.md)

在云鸢里查看火山引擎账户、账单、云服务器、磁盘、快照和网络。支持启动、
停止、释放实例及准备网络。需要确认的操作由云鸢发起确认。

## 凭据和权限

使用专用 IAM 子账号的 AccessKey ID 和 AccessKey Secret，并按使用的工具
授权。目录推荐账单读取 `BillingCenterReadOnlyAccess` 和实例管理
`ECSFullAccess`。查看资源与管理网络还可能需要列举项目、读取 EBS 磁盘
和快照，以及管理 VPC 的权限。

在云鸢中接入凭据。云鸢每次调用时通过 MCP 元数据把两个字段交给本机
stdio 进程。

## 构建与打包

使用 Go 1.26.12、Make、jq 和 zip。先执行 `make build` 再执行
`go test ./...`，供契约套件启动 stdio 程序。执行 `make package`
可生成 Linux、macOS 和 Windows 的 amd64 与 arm64 包。另有用于
读取包元数据的 `any` 包。

## 图标

1.0.0 使用云鸢的首字显示。离线构建期间无法核实厂商公开的品牌使用规范。
