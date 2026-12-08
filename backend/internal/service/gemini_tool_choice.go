package service

import (
	"encoding/json"
	"strings"
)

// OpenAI / Claude 协议的强制调工具 → Gemini toolConfig.functionCallingConfig。
//
// 以前 chat / responses / messages 经 Gemini 号转发时 tool_choice 一律丢掉（hoyo 等逆向接口收到
// 强制调用会 400），required / 指定函数在所有号上都静默变成 AUTO：上游回 200，但模型可能不调工具，
// 客户端拿不到要的 tool call 也看不到报错。sub2api#241 之后不支持的号在 route_missing_caps 里声明
// forced_tool_call，选号优先避开，所以这里照客户端的意思转：
//
//	Claude {"type":"any"}            / chat "required"            → {"mode":"ANY"}
//	Claude {"type":"tool","name":X}  / chat 指定函数 X（含 function_call {"name":X}）
//	                                                              → {"mode":"ANY","allowedFunctionNames":[X]}
//
// 只在请求里有 functionDeclarations 时转（ANY 没有可调的函数上游会 400）；指定的函数不在声明里时不转。
// auto / none 维持原样（不写 toolConfig），避免给本来能过的请求加新字段。
//
// 组里只剩声明缺 forced_tool_call 的号时请求仍会发给它，这时 dropGeminiForcedToolChoiceFor 把强制调用
// 去掉，行为和以前一样（降级成 AUTO，而不是让客户拿到 400）。

// claudeToolChoiceForcedFunction 解析 Claude tool_choice：forced 表示要求必须调工具，name 非空时只许调这一个。
func claudeToolChoiceForcedFunction(choice any) (forced bool, name string) {
	m, ok := choice.(map[string]any)
	if !ok {
		return false, ""
	}
	typ, _ := m["type"].(string)
	switch strings.ToLower(strings.TrimSpace(typ)) {
	case "any":
		return true, ""
	case "tool":
		n, _ := m["name"].(string)
		n = strings.TrimSpace(n)
		return n != "", n
	}
	return false, ""
}

// chatToolChoiceForcedFunction 解析 Chat Completions 的 tool_choice（及旧字段 function_call）。
func chatToolChoiceForcedFunction(toolChoice, functionCall json.RawMessage) (forced bool, name string) {
	if len(toolChoice) > 0 {
		var s string
		if json.Unmarshal(toolChoice, &s) == nil {
			return strings.EqualFold(strings.TrimSpace(s), "required"), ""
		}
		var obj struct {
			Type     string `json:"type"`
			Name     string `json:"name"`
			Function *struct {
				Name string `json:"name"`
			} `json:"function"`
		}
		if json.Unmarshal(toolChoice, &obj) == nil && strings.EqualFold(strings.TrimSpace(obj.Type), "function") {
			n := strings.TrimSpace(obj.Name)
			if n == "" && obj.Function != nil {
				n = strings.TrimSpace(obj.Function.Name)
			}
			return n != "", n
		}
		return false, ""
	}
	if len(functionCall) > 0 {
		var obj struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(functionCall, &obj) == nil {
			n := strings.TrimSpace(obj.Name)
			return n != "", n
		}
	}
	return false, ""
}

// geminiDeclaredFunctionNames 返回 Gemini 请求 tools 里声明的函数名。
func geminiDeclaredFunctionNames(req map[string]any) map[string]struct{} {
	names := map[string]struct{}{}
	tools, _ := req["tools"].([]any)
	for _, raw := range tools {
		tool, _ := raw.(map[string]any)
		decls, _ := tool["functionDeclarations"].([]any)
		for _, d := range decls {
			dm, _ := d.(map[string]any)
			if n, _ := dm["name"].(string); n != "" {
				names[n] = struct{}{}
			}
		}
	}
	return names
}

// setGeminiForcedFunctionCalling 在 Gemini 请求（map 形式）上写 functionCallingConfig.mode=ANY，
// name 非空时再限定 allowedFunctionNames。没有函数声明、或指定的函数不在声明里时不写，返回 false。
// toolConfig 里已有的其它字段（includeServerSideToolInvocations 等）保留。
func setGeminiForcedFunctionCalling(req map[string]any, forced bool, name string) bool {
	if !forced {
		return false
	}
	declared := geminiDeclaredFunctionNames(req)
	if len(declared) == 0 {
		return false
	}
	fcc := map[string]any{"mode": "ANY"}
	if name != "" {
		if _, ok := declared[name]; !ok {
			return false
		}
		fcc["allowedFunctionNames"] = []any{name}
	}
	toolConfig, _ := req["toolConfig"].(map[string]any)
	if toolConfig == nil {
		toolConfig = map[string]any{}
		req["toolConfig"] = toolConfig
	}
	toolConfig["functionCallingConfig"] = fcc
	return true
}

// dropGeminiForcedToolChoiceFor：账号声明缺 forced_tool_call（例如 hoyorouter）时去掉转换出来的强制调用，
// 退回以前「不带 toolConfig.functionCallingConfig」的请求，免得只剩它的组里客户拿到 400。
// 只去掉 ANY / VALIDATED；其它 toolConfig 字段不动。
func dropGeminiForcedToolChoiceFor(account *Account, model string, geminiReq []byte) []byte {
	if account == nil || !account.RouteMissingCapabilityForModel(RouteCapForcedToolCall, model) || !geminiNativeForcesToolCall(geminiReq) {
		return geminiReq
	}
	var req map[string]any
	if json.Unmarshal(geminiReq, &req) != nil {
		return geminiReq
	}
	for _, key := range []string{"toolConfig", "tool_config"} {
		toolConfig, ok := req[key].(map[string]any)
		if !ok {
			continue
		}
		delete(toolConfig, "functionCallingConfig")
		delete(toolConfig, "function_calling_config")
		if len(toolConfig) == 0 {
			delete(req, key)
		}
	}
	out, err := json.Marshal(req)
	if err != nil {
		return geminiReq
	}
	return out
}
