package volcengine

import (
	"fmt"
	"strings"
)

// The vendor preview strings are from the core's 30db0f6 agenttext catalog.
var messages = map[string]LocalText{
	"mcp.result.hidden":                   {ZH: "[已隐藏]", EN: "[hidden]"},
	"ops.preview.price_on_volcengine":     {ZH: "以火山引擎页面为准", EN: "Check the price in Volcano Engine"},
	"ops.preview.release_server":          {ZH: "释放服务器", EN: "Release server"},
	"ops.preview.start_server":            {ZH: "启动服务器", EN: "Start server"},
	"ops.preview.start_server_cost":       {ZH: "启动后可能产生费用，金额以火山引擎页面为准。", EN: "Starting this server may incur charges; check the price in Volcano Engine."},
	"ops.preview.stop_server":             {ZH: "停止服务器", EN: "Stop server"},
	"ops.preview.system_disk_with_server": {ZH: "系统盘会随服务器一起删除", EN: "The system disk is deleted along with the server."},
}

func text(locale, key string, values map[string]any) string {
	entry := messages[key]
	value := entry.ZH
	if locale == "en" && entry.EN != "" {
		value = entry.EN
	}
	if value == "" {
		return key
	}
	for name, replacement := range values {
		value = strings.ReplaceAll(value, "{"+name+"}", fmt.Sprint(replacement))
	}
	return value
}
