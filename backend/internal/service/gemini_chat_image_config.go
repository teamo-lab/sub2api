package service

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Chat Completions / Responses 客户端经 Gemini 号出图时的尺寸参数。
//
// OpenAI 协议没有出图尺寸字段，Gemini 官方 OpenAI 兼容接口和 new-api 都约定放在
// extra_body.google.image_config（aspect_ratio / image_size，nano-banana-3 起还有 background / task）。
// 两条 chat → Gemini 转换链路（借道 Claude 的旧链路和直转）都不读这个字段，于是 chat 客户端要
// 2K / 4K / 8K 一律拿到上游默认的 1K，计费档位也是空（落到默认 2K）。这里从原始请求体读出来，
// 补进 generationConfig.imageConfig，并给计费返回档位。
//
// 认这几种写法（先出现的优先）：
//   - extra_body.google.image_config：Gemini 官方 OpenAI 兼容接口、new-api 的写法；
//   - extra_body.google.generation_config.image_config：TeamoRouter router 单测里用的写法；
//   - google.image_config / google.generation_config.image_config：OpenAI SDK 把 extra_body 合并到顶层后的样子；
//   - image_config：直接写在顶层。
//
// 每个字段只收 Gemini 认的取值（image_size 512 / 1K / 2K / 4K / 8K，aspect_ratio 14 种比例和 auto，
// background、task 的枚举）：有的客户端把 OpenAI 的写法（size=auto / 1024x1024、比例 16x9）照搬过来，
// 原样转给上游会整条 400（以前这个字段被忽略、请求照常出 1K），所以认不出的值丢掉。

var geminiChatImageConfigPaths = []string{
	"extra_body.google.image_config",
	"extra_body.google.generation_config.image_config",
	"google.image_config",
	"google.generation_config.image_config",
	"image_config",
}

// geminiChatImageConfigValues 是各字段 Gemini 接受的值（imageSize / background / task 不区分大小写，统一转大写）。
var geminiChatImageConfigValues = map[string]map[string]bool{
	"imageSize": {"512": true, "1K": true, "2K": true, "4K": true, ImageBillingSize8K: true},
	"aspectRatio": {
		"1:1": true, "1:4": true, "1:8": true, "2:3": true, "3:2": true, "3:4": true, "4:1": true,
		"4:3": true, "4:5": true, "5:4": true, "8:1": true, "9:16": true, "16:9": true, "21:9": true, "auto": true,
	},
	"background": {"AUTO": true, "TRANSPARENT": true, "OPAQUE": true},
	"task":       {"UPSCALE": true, "SVG_LAYERING": true},
}

// geminiChatImageConfigFields 是 Gemini imageConfig 里能从 chat 请求透传的字段：客户端字段名（snake / camel）→ Gemini 字段名。
var geminiChatImageConfigFields = []struct{ snake, camel string }{
	{"aspect_ratio", "aspectRatio"},
	{"image_size", "imageSize"},
	{"background", "background"},
	{"task", "task"},
}

// geminiChatImageConfigFromBody 从 Chat Completions / Responses 原始请求体读出 Gemini imageConfig，没有返回 nil。
func geminiChatImageConfigFromBody(body []byte) map[string]any {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil
	}
	for _, path := range geminiChatImageConfigPaths {
		node := gjson.GetBytes(body, path)
		if !node.IsObject() {
			continue
		}
		cfg := map[string]any{}
		for _, f := range geminiChatImageConfigFields {
			v := node.Get(f.snake)
			if !v.Exists() {
				v = node.Get(f.camel)
			}
			if v.Type != gjson.String {
				continue
			}
			s := strings.TrimSpace(v.String())
			if s == "" {
				continue
			}
			if f.camel == "aspectRatio" {
				s = strings.ToLower(s)
			} else {
				s = strings.ToUpper(s)
			}
			if !geminiChatImageConfigValues[f.camel][s] {
				continue
			}
			cfg[f.camel] = s
		}
		if len(cfg) > 0 {
			return cfg
		}
	}
	return nil
}

// applyGeminiChatImageConfig 把 chat 请求里的出图参数补进 Gemini 请求的 generationConfig.imageConfig
// （已有的字段不覆盖），返回新请求体和计费用的出图尺寸（客户端没给返回空）。
// Images API 客户端自己构造 imageConfig（见 gemini_images.go），不走这里。
func applyGeminiChatImageConfig(geminiReq []byte, originalBody []byte, client *geminiOpenAICompatClient) ([]byte, string) {
	if client != nil && client.images != nil {
		return geminiReq, ""
	}
	cfg := geminiChatImageConfigFromBody(originalBody)
	if len(cfg) == 0 {
		return geminiReq, ""
	}
	out := geminiReq
	for key, value := range cfg {
		path := "generationConfig.imageConfig." + key
		if gjson.GetBytes(out, path).Exists() {
			continue
		}
		if updated, err := sjson.SetBytes(out, path, value); err == nil {
			out = updated
		}
	}
	return out, strings.TrimSpace(gjson.GetBytes(out, "generationConfig.imageConfig.imageSize").String())
}
