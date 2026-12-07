package review

import (
	"encoding/json"
	"strings"
	"testing"
)

// dropped_reasons is additive: it must be present when findings were dropped,
// sum to coverage.dropped, and stay out of the JSON when nothing was dropped.
func TestMachineBlockDroppedReasonsSumToDropped(t *testing.T) {
	reasons := map[string]int{"file not in diff": 2, "confidence below 0.6": 1}
	in := SummaryInput{
		Meta:           Meta{Number: 7, Repo: "o/r"},
		Commit:         "sha1",
		Verdict:        Verdict{Decision: "approve"},
		Dropped:        3,
		DroppedReasons: reasons,
	}
	raw := MachineBlock(in)
	body := extractMachineJSON(t, raw)

	var got struct {
		Coverage MachineCoverage `json:"coverage"`
	}
	if err := json.Unmarshal([]byte(body), &got); err != nil {
		t.Fatalf("decode machine block: %v", err)
	}
	if got.Coverage.Dropped != 3 {
		t.Fatalf("coverage.dropped = %d, want 3", got.Coverage.Dropped)
	}
	sum := 0
	for _, n := range got.Coverage.DroppedReasons {
		sum += n
	}
	if sum != got.Coverage.Dropped {
		t.Fatalf("dropped_reasons sum = %d, want %d (%+v)", sum, got.Coverage.Dropped, got.Coverage.DroppedReasons)
	}
	if got.Coverage.DroppedReasons["file not in diff"] != 2 {
		t.Fatalf("dropped_reasons = %+v", got.Coverage.DroppedReasons)
	}

	// Additive and optional: no drops means no field at all.
	empty := extractMachineJSON(t, MachineBlock(SummaryInput{
		Meta: Meta{Number: 7, Repo: "o/r"}, Commit: "sha1",
		Verdict: Verdict{Decision: "approve"},
	}))
	if strings.Contains(empty, "dropped_reasons") {
		t.Fatalf("machine block carries dropped_reasons with nothing dropped: %s", empty)
	}
}

// An empty diff is not a silent skip: the block says incomplete with a reason.
func TestIncompleteBlockEmptyDiff(t *testing.T) {
	raw := IncompleteBlock(7, "o/r", ReasonEmptyDiff)
	if !strings.HasPrefix(raw, machineMarker) {
		t.Fatalf("block does not open with the marker: %q", raw)
	}
	if !strings.HasSuffix(raw, "-->\n") {
		t.Fatalf("block is not terminated: %q", raw)
	}
	var got struct {
		Schema int           `json:"schema"`
		PR     int           `json:"pr"`
		Repo   string        `json:"repo"`
		Status MachineStatus `json:"status"`
		Reason string        `json:"reason"`
	}
	if err := json.Unmarshal([]byte(extractMachineJSON(t, raw)), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.Status != StatusIncomplete || got.Reason != "empty_diff" || got.PR != 7 || got.Repo != "o/r" {
		t.Fatalf("block = %+v, want status incomplete reason empty_diff", got)
	}
	if got.Schema != MachineBlockVersion {
		t.Fatalf("schema = %d, want %d", got.Schema, MachineBlockVersion)
	}
}

// extractMachineJSON pulls the JSON payload out of the hidden comment.
func extractMachineJSON(t *testing.T, raw string) string {
	t.Helper()
	start := strings.Index(raw, "{")
	end := strings.LastIndex(raw, "}")
	if start < 0 || end < start {
		t.Fatalf("no JSON payload in %q", raw)
	}
	return raw[start : end+1]
}
