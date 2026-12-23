# 云鸢火山引擎插件

[English](README.md)

在云鸢里查看火山引擎账户、账单、云服务器、磁盘、快照和网络。支持启动、
停止、释放实例及准备网络。需要确认的操作由云鸢发起确认。

## 连接火山引擎账号

在云鸢里安装插件，填专用 IAM 子用户的 AccessKey ID 和 AccessKey Secret，
不要用主账号的。页面上的「查看教程」有逐步说明。下面两项系统策略一次加全：

| 系统策略 | 用途 |
| --- | --- |
| `ECSFullAccess` | 实例、磁盘、快照和网络 |
| `BillingCenterReadOnlyAccess` | 余额和账单 |

火山引擎的请求要用密钥签名，所以云鸢每次调用时把密钥交给插件。

## 构建与打包

使用 Go 1.26.12、Make、jq 和 zip。先执行 `make build` 再执行
`go test ./...`，供契约套件启动 stdio 程序。执行 `make package`
可生成 Linux、macOS 和 Windows 的 amd64 与 arm64 包。另有用于
读取包元数据的 `any` 包。

## 图标

1.0.0 使用云鸢的首字显示。离线构建期间无法核实厂商公开的品牌使用规范。
