package domain

import "strings"

// UpstreamObject returns the raw upstream model object preserved during
// discovery, when present. Parsers keep the full object under "upstream" in
// unified metadata so known and future fields survive the trip to the
// catalogue API.
func UpstreamObject(metadata map[string]any) map[string]any {
	if metadata == nil {
		return nil
	}
	if raw, ok := metadata["upstream"].(map[string]any); ok {
		return raw
	}
	return nil
}

// InputModalities and OutputModalities report the declared modalities from the
// preserved upstream object. Both the flat (vLLM, atlascloud) and nested
// architecture (llama.cpp, OpenRouter) shapes are read.
func InputModalities(metadata map[string]any) []string {
	raw := UpstreamObject(metadata)
	if raw == nil {
		raw = metadata
	}
	if raw == nil {
		return nil
	}
	if mods := stringSliceFromAny(raw["input_modalities"]); len(mods) > 0 {
		return mods
	}
	if arch, ok := raw["architecture"].(map[string]any); ok {
		return stringSliceFromAny(arch["input_modalities"])
	}
	return nil
}

func OutputModalities(metadata map[string]any) []string {
	raw := UpstreamObject(metadata)
	if raw == nil {
		raw = metadata
	}
	if raw == nil {
		return nil
	}
	if mods := stringSliceFromAny(raw["output_modalities"]); len(mods) > 0 {
		return mods
	}
	if arch, ok := raw["architecture"].(map[string]any); ok {
		return stringSliceFromAny(arch["output_modalities"])
	}
	return nil
}

// ThinkingLevels returns the advertised reasoning-effort levels, accepting
// the flat thinking_levels shape or the nested effort/reasoning shapes.
func ThinkingLevels(metadata map[string]any) []string {
	raw := UpstreamObject(metadata)
	if raw == nil {
		raw = metadata
	}
	if raw == nil {
		return nil
	}
	if levels := stringSliceFromAny(raw["thinking_levels"]); len(levels) > 0 {
		return levels
	}
	if effort, ok := raw["effort"].(map[string]any); ok {
		if levels := stringSliceFromAny(effort["supported_levels"]); len(levels) > 0 {
			return levels
		}
	}
	if reasoning, ok := raw["reasoning"].(map[string]any); ok {
		if levels := stringSliceFromAny(reasoning["supported_efforts"]); len(levels) > 0 {
			return levels
		}
	}
	return nil
}

// DeclaredVision reports whether the upstream object claims image input via
// supports_vision, a vision capability, or image/video input modalities.
// "multimodal" alone is not vision: llama.cpp sets it for any projector,
// including audio-only ones, so only the precise signals count.
func DeclaredVision(metadata map[string]any) bool {
	raw := UpstreamObject(metadata)
	if raw == nil {
		raw = metadata
	}
	if raw == nil {
		return false
	}
	if b, ok := raw["supports_vision"].(bool); ok && b {
		return true
	}
	if caps := stringSliceFromAny(raw["capabilities"]); len(caps) > 0 {
		for _, c := range caps {
			switch strings.ToLower(c) {
			case "vision", "image", "image-understanding":
				return true
			}
		}
	}
	for _, m := range InputModalities(metadata) {
		if strings.EqualFold(m, "image") || strings.EqualFold(m, "video") {
			return true
		}
	}
	return false
}

// sensitiveMetadataKeys are upstream fields that can carry host paths or
// credentials (llama.cpp status.args/path/preset, vLLM root/permission) and
// must never be exposed through the catalogue API.
var sensitiveMetadataKeys = map[string]struct{}{
	"root": {}, "permission": {}, "path": {}, "preset": {}, "source": {},
	"status": {}, "args": {}, "api_key": {}, "apikey": {}, "token": {},
	"hf_token": {}, "authorization": {}, "password": {}, "secret": {},
}

// internalMetadataKeys are Olla's own bookkeeping keys, not upstream data.
var internalMetadataKeys = map[string]struct{}{
	"platforms": {}, "last_seen": {}, "metadata_confidence": {}, "platform": {},
	"model_type": {}, "max_context_length": {}, "digest": {}, "capabilities": {},
	"type": {},
}

// SanitizedMetadata returns the metadata map safe to expose to clients: Olla's
// internal bookkeeping keys are dropped and the preserved upstream object is
// stripped of host paths and credentials.
func SanitizedMetadata(metadata map[string]any) map[string]any {
	if metadata == nil {
		return nil
	}
	out := make(map[string]any, len(metadata))
	for k, v := range metadata {
		if _, skip := internalMetadataKeys[k]; skip {
			continue
		}
		if k == "upstream" {
			if m, ok := v.(map[string]any); ok {
				out[k] = sanitizeUpstream(m)
				continue
			}
		}
		out[k] = v
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func sanitizeUpstream(obj map[string]any) map[string]any {
	if obj == nil {
		return nil
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		if _, skip := sensitiveMetadataKeys[strings.ToLower(k)]; skip {
			continue
		}
		out[k] = sanitizeValue(v)
	}
	return out
}

func sanitizeValue(v any) any {
	switch t := v.(type) {
	case map[string]any:
		return sanitizeUpstream(t)
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			out[i] = sanitizeValue(item)
		}
		return out
	default:
		return v
	}
}

func stringSliceFromAny(v any) []string {
	switch s := v.(type) {
	case []string:
		return s
	case []any:
		out := make([]string, 0, len(s))
		for _, item := range s {
			if str, ok := item.(string); ok {
				out = append(out, str)
			}
		}
		if len(out) > 0 {
			return out
		}
	}
	return nil
}
