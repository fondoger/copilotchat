package localproxy

// normalizeFunctionSchema produces a pure, deterministic JSON Schema safe for
// Gemini function declarations (e.g. pruning undeclared
// required fields, fixing Draft-04 boolean bounds and type arrays).
func normalizeFunctionSchema(schema any) object {
	out := normalizeSchemaNode(schema)
	if out == nil {
		out = object{}
	}
	if _, hasType := out["type"]; !hasType {
		if _, hasAny := out["anyOf"]; !hasAny {
			if _, hasOne := out["oneOf"]; !hasOne {
				out["type"] = "object"
			}
		}
	}
	if out["type"] == "object" {
		if _, hasProps := out["properties"]; !hasProps {
			out["properties"] = object{}
		}
	}
	return out
}

func normalizeSchemaList(list []any) []any {
	out := make([]any, len(list))
	for i, elem := range list {
		out[i] = normalizeSchemaNode(elem)
	}
	return out
}

func normalizeSchemaNode(v any) object {
	if _, isBool := v.(bool); isBool {
		return object{}
	}
	src := obj(v)
	if src == nil {
		return object{}
	}
	dst := make(object, len(src))
	for k, val := range src {
		switch k {
		case "$schema", "$id", "$comment":
			continue
		case "exclusiveMinimum", "exclusiveMaximum":
			// Draft-04 used booleans; strict validators expect numbers.
			if _, isBool := val.(bool); isBool {
				continue
			}
			dst[k] = val
		case "properties", "$defs", "definitions":
			if m := obj(val); m != nil {
				copied := make(object, len(m))
				for pk, pv := range m {
					copied[pk] = normalizeSchemaNode(pv)
				}
				dst[k] = copied
			}
		case "additionalProperties":
			if _, isBool := val.(bool); isBool {
				dst[k] = val
			} else if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "items":
			if list := array(val); list != nil {
				// Draft-07 tuple items array -> Draft 2020-12 prefixItems.
				dst["prefixItems"] = normalizeSchemaList(list)
			} else if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "prefixItems", "anyOf", "oneOf", "allOf":
			if list := array(val); list != nil {
				dst[k] = normalizeSchemaList(list)
			}
		case "not":
			if val != nil {
				dst[k] = normalizeSchemaNode(val)
			}
		case "type":
			// Type arrays are converted deterministically after the loop so they
			// never collide with an existing anyOf depending on map iteration order.
			if array(val) == nil {
				dst[k] = val
			}
		default:
			dst[k] = val
		}
	}
	if list := array(src["type"]); list != nil {
		branches := make([]any, 0, len(list))
		seen := make(map[string]bool, len(list))
		for _, item := range list {
			if s, ok := item.(string); ok && s != "" && !seen[s] {
				seen[s] = true
				branches = append(branches, object{"type": s})
			}
		}
		if len(branches) == 1 {
			dst["type"] = obj(branches[0])["type"]
		} else if len(branches) > 1 {
			if existing := array(dst["anyOf"]); existing != nil {
				delete(dst, "anyOf")
				allOf := append([]any(nil), array(dst["allOf"])...)
				allOf = append(allOf, object{"anyOf": existing}, object{"anyOf": branches})
				dst["allOf"] = allOf
			} else {
				dst["anyOf"] = branches
			}
		}
	}
	// Draft-04 boolean exclusiveMinimum/exclusiveMaximum -> Draft-07+ numeric form.
	for _, pair := range [][2]string{{"exclusiveMinimum", "minimum"}, {"exclusiveMaximum", "maximum"}} {
		if b, ok := src[pair[0]].(bool); ok && b {
			if bound, exists := dst[pair[1]]; exists {
				dst[pair[0]] = bound
				delete(dst, pair[1])
			}
		}
	}
	// Gemini rejects any required field that is not declared in properties.
	if req := array(dst["required"]); req != nil {
		props := obj(dst["properties"])
		filtered := make([]any, 0, len(req))
		seen := make(map[string]bool, len(req))
		for _, item := range req {
			name, ok := item.(string)
			if !ok || name == "" || seen[name] {
				continue
			}
			if _, declared := props[name]; !declared {
				continue
			}
			seen[name] = true
			filtered = append(filtered, name)
		}
		if len(filtered) > 0 {
			dst["required"] = filtered
		} else {
			delete(dst, "required")
		}
	}
	if text(dst["type"]) == "object" && dst["properties"] == nil && dst["additionalProperties"] == nil {
		dst["properties"] = object{}
	}
	return dst
}
