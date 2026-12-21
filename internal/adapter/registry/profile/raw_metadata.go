package profile

// rawModelObjects decodes the complete upstream model objects from a listing
// response so parsers can preserve fields they do not model explicitly. It
// returns nil when the response cannot be decoded as the expected envelope.
func rawModelObjects(data []byte, field, key string) map[string]map[string]any {
	if len(data) == 0 {
		return nil
	}
	var envelope map[string]any
	if err := json.Unmarshal(data, &envelope); err != nil {
		return nil
	}
	rawList, ok := envelope[field].([]any)
	if !ok || len(rawList) == 0 {
		return nil
	}
	result := make(map[string]map[string]any, len(rawList))
	for _, rawItem := range rawList {
		item, ok := rawItem.(map[string]any)
		if !ok {
			continue
		}
		id, _ := item[key].(string)
		if id == "" {
			continue
		}
		result[id] = item
	}
	return result
}

func rawObject(data []byte) map[string]any {
	if len(data) == 0 {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil
	}
	return obj
}
