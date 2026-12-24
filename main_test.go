package main

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"google.golang.org/api/sheets/v4"
)

func TestJSONReport(t *testing.T) {
	var out bytes.Buffer
	checks := []result{
		{label: "Schema valid", status: statusOK, detail: "omitted raw detail"},
		{label: "Date formats", status: statusWarn},
		{label: "Reference sheet \"sample\"",
			status: statusError, detail: "omitted reference detail"},
		{label: "Write permission", status: statusSkip},
	}
	if err := writeJSONReport(&out, checks, nil); err != nil {
		t.Fatal(err)
	}
	var report struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
		Warnings int `json:"warnings"`
		Errors   int `json:"errors"`
	}
	if err := json.Unmarshal(out.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if len(report.Checks) != 4 || report.Warnings != 1 || report.Errors != 1 {
		t.Fatalf("unexpected report: %s", &out)
	}
	names := []string{"Schema valid", "Date formats", "Reference sheet", "Write permission"}
	statuses := []string{"ok", "warning", "error", "skipped"}
	for i, check := range report.Checks {
		if check.Name != names[i] || check.Status != statuses[i] {
			t.Errorf("check %d: %+v", i, check)
		}
	}
	if strings.Contains(out.String(), "omitted") || strings.Contains(out.String(), "sample") {
		t.Errorf("report should omit input-specific detail: %s", &out)
	}
}

func TestRunChecksRecordsFailureWithoutNetwork(t *testing.T) {
	var seen []result
	checks := runChecks(context.Background(), appConfig{}, func(r result) {
		seen = append(seen, r)
	})
	if len(checks) != 1 || checks[0].status != statusError ||
		len(seen) != 1 || seen[0] != checks[0] {
		t.Fatalf("expected one recorded credential failure, got %+v and %+v", checks, seen)
	}
}

func TestCheckTestIDs(t *testing.T) {
	tests := []struct {
		name   string
		rows   [][]any
		status status
		detail string
	}{
		{
			"distinct IDs and sparse rows",
			[][]any{{"x", "testId"}, {"x", "Case"}, nil, {"x"}, {"x", nil}, {"x", "case"}, {"x", "a b"}},
			statusOK, "all valid",
		},
		{
			"repeated IDs refer back to the first occurrence",
			[][]any{{"", "alpha"}, nil, {"", "alpha"}, {"", "alpha"}},
			statusWarn, "row 4 duplicates row 2; row 5 duplicates row 2",
		},
		{
			"trim for comparison without printing the ID",
			[][]any{{"", "\talpha"}, {"", "alpha "}},
			statusWarn, "whitespace in row 2; whitespace in row 3; row 3 duplicates row 2",
		},
		{
			"blank IDs do not form a duplicate group",
			[][]any{{"", ""}, {"", " "}, {"", ""}},
			statusWarn, "whitespace in row 3",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := append([][]any{{"disabledUntil", "testId"}}, tt.rows...)
			vr := &sheets.ValueRange{Values: values}
			col, _, schema := checkSchemaValid(vr, "example")
			if schema.status != statusOK {
				t.Fatal(schema)
			}
			got := checkTestIDs(vr, col)
			if got.status != tt.status || got.detail != tt.detail {
				t.Errorf("got %+v, want status %v, detail %q", got, tt.status, tt.detail)
			}
		})
	}
}

func TestSuppressedTests(t *testing.T) {
	header := []any{"testId", "disabledUntil"}
	primary := [][]any{header, {"a  Test", "2026-01-10"}, {"past", "2026-01-09"}, {"bad", "soon"}, {"short"}, {"later", "2026-03-01"}}
	reference := [][]any{header, {"A test", "2026-02-01"}, {"", "2026-02-01"}}
	got := suppressedTests([][][]any{primary, reference}, "2026-01-10")
	want := []suppressedTest{{"A test", "2026-02-01"}, {"later", "2026-03-01"}}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	var out bytes.Buffer
	if err := writeJSONReport(&out, nil, suppressedTests(nil, "2026-01-10")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), `"suppressed":[]`) {
		t.Errorf("requested empty list must be present: %s", &out)
	}
}
