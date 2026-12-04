package portal

import "encoding/json"

// mergeConnectRuns folds consecutive connect events from the same authenticated
// source and decision into the newest event, adding "count" and "first_ts".
func mergeConnectRuns(raw json.RawMessage) (json.RawMessage, error) {
	var events []map[string]json.RawMessage
	if err := json.Unmarshal(raw, &events); err != nil {
		return nil, err
	}
	str := func(e map[string]json.RawMessage, k string) string {
		var s string
		json.Unmarshal(e[k], &s)
		return s
	}
	source := func(e map[string]json.RawMessage) [5]string {
		return [5]string{str(e, "peer_fp"), str(e, "peer_name"), str(e, "decision"), str(e, "grant_id"), str(e, "credential_id")}
	}
	out := make([]map[string]json.RawMessage, 0, len(events))
	var (
		hasRun    bool
		runSource [5]string
		runCount  int
		runFirst  json.RawMessage
	)
	for _, e := range events {
		if str(e, "type") != "connect" {
			out = append(out, e)
			hasRun = false
			continue
		}
		src := source(e)
		if hasRun && src == runSource {
			runCount++
			count, _ := json.Marshal(runCount)
			e["count"], e["first_ts"] = count, runFirst
			out[len(out)-1] = e
			continue
		}
		out = append(out, e)
		hasRun, runSource, runCount, runFirst = true, src, 1, e["ts"]
	}
	return json.Marshal(out)
}
