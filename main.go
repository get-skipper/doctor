package main

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
	"google.golang.org/api/googleapi"
	"google.golang.org/api/option"
	"google.golang.org/api/sheets/v4"
)

var version = "dev"

type status int

const (
	statusOK status = iota
	statusWarn
	statusError
	statusSkip
)

type result struct {
	label  string
	status status
	detail string
}

type appConfig struct {
	spreadsheetID   string
	credentialsPath string
	credentialsB64  string
	sheetName       string
	referenceSheets []string
	// onRows, when set, receives the rows of every sheet that was read.
	onRows func([][]any)
	// checkWrite probes editor access, which needs the full Sheets scope.
	checkWrite bool
	// Optional policy checks on the main sheet; zero values turn them off.
	maxExpiredDays  int
	maxDisabledDays int
	knownIDs        map[string]bool
	// apiOptions lets tests point the Sheets client at a fake server.
	apiOptions []option.ClientOption
}

const (
	sheetsScope         = "https://www.googleapis.com/auth/spreadsheets"
	sheetsReadOnlyScope = sheetsScope + ".readonly"
)

const (
	colorGreen  = 32
	colorYellow = 33
	colorRed    = 31
	colorGray   = 90
)

func main() {
	var spreadsheetID, sheetName string
	credentialsPath := flag.String("credentials", credentialsFileFromEnv(), "Path to service account JSON")
	flag.StringVar(&spreadsheetID, "spreadsheet-id", os.Getenv("SKIPPER_SPREADSHEET_ID"), "Spreadsheet ID")
	flag.StringVar(&sheetName, "sheet-name", os.Getenv("SKIPPER_SHEET_NAME"), "Sheet name (optional, uses first sheet if empty)")
	refSheets := flag.String("reference-sheets", os.Getenv("SKIPPER_REFERENCE_SHEETS"), "Comma-separated reference sheet names (optional)")
	showVersion := flag.Bool("version", false, "Show version")
	jsonOutput := flag.Bool("json", false, "Print a JSON report to stdout")
	listSuppressed := flag.Bool("list-suppressed", false, "With --json, include the IDs and dates of currently disabled tests")
	checkWrite := flag.Bool("check-write", os.Getenv("SKIPPER_MODE") == "sync", "Also check editor access, needed for sync mode (default when SKIPPER_MODE=sync)")
	maxExpired := flag.Int("max-expired-days", 0, "Warn about rows expired more than this many days ago (0 = off)")
	envMaxDisabled, envErr := strconv.Atoi(cmp.Or(os.Getenv("SKIPPER_MAX_QUARANTINE_DAYS"), "0"))
	maxDisabled := flag.Int("max-disabled-days", envMaxDisabled, "Warn about rows disabled more than this many days ahead (0 = off; default SKIPPER_MAX_QUARANTINE_DAYS)")
	testIDsFile := flag.String("test-ids", "", "File with one test ID per line; warn about rows that match none")
	flag.Parse()

	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg := appConfig{
		spreadsheetID:   spreadsheetID,
		credentialsPath: *credentialsPath,
		credentialsB64:  os.Getenv("GOOGLE_CREDS_B64"),
		sheetName:       sheetName,
		checkWrite:      *checkWrite,
	}

	if *refSheets != "" {
		cfg.referenceSheets = strings.Split(*refSheets, ",")
		for i, s := range cfg.referenceSheets {
			cfg.referenceSheets[i] = strings.TrimSpace(s)
		}
	}

	if envErr != nil {
		fmt.Fprintln(os.Stderr, "Error: SKIPPER_MAX_QUARANTINE_DAYS must be a number")
		os.Exit(2)
	}
	cfg.maxExpiredDays, cfg.maxDisabledDays = *maxExpired, *maxDisabled
	if *testIDsFile != "" {
		known, err := readTestIDs(*testIDsFile)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Error: --test-ids:", err)
			os.Exit(2)
		}
		cfg.knownIDs = known
	}

	if cfg.spreadsheetID == "" {
		fmt.Fprintf(os.Stderr, "Error: spreadsheet-id required (set via --spreadsheet-id or SKIPPER_SPREADSHEET_ID)\n")
		os.Exit(2)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var rows [][][]any
	if *listSuppressed {
		cfg.onRows = func(r [][]any) { rows = append(rows, r) }
	}

	var reportCheck func(result)
	if !*jsonOutput {
		fmt.Println("\nSkipper doctor — checking your setup")
		reportCheck = printResult
	}
	results := runChecks(ctx, cfg, reportCheck)
	if *jsonOutput {
		var disabled []suppressedTest
		if *listSuppressed {
			disabled = suppressedTests(rows, time.Now().UTC().Format(time.DateOnly))
		}
		if err := writeJSONReport(os.Stdout, results, disabled); err != nil {
			fmt.Fprintln(os.Stderr, "Error: could not write JSON report:", err)
			os.Exit(2)
		}
	} else {
		printSummary(results)
	}

	os.Exit(exitCode(results))
}

// credentialsFileFromEnv prefers the plugins' name; GOOGLE_CREDENTIALS_FILE is deprecated.
func credentialsFileFromEnv() string {
	return cmp.Or(os.Getenv("SKIPPER_CREDENTIALS_FILE"), os.Getenv("GOOGLE_CREDENTIALS_FILE"))
}

// exitCode is 1 when any check warned or failed.
func exitCode(results []result) int {
	for _, r := range results {
		if r.status == statusWarn || r.status == statusError {
			return 1
		}
	}
	return 0
}

func runChecks(ctx context.Context, cfg appConfig, reportCheck func(result)) []result {
	var results []result
	record := func(r result) {
		results = append(results, r)
		if reportCheck != nil {
			reportCheck(r)
		}
	}

	// Step 1: Credentials
	credJSON, res := checkCredentials(cfg)
	record(res)
	if res.status == statusError {
		return results
	}

	// Step 2: Sheets API service
	scope := sheetsReadOnlyScope
	if cfg.checkWrite {
		scope = sheetsScope
	}
	svc, res := buildSheetsService(ctx, credJSON, scope, cfg.apiOptions...)
	record(res)
	if res.status == statusError {
		return results
	}

	// Step 2b: API reachability
	spreadsheet, latency, res := checkAPIReachable(ctx, svc, cfg.spreadsheetID)
	record(res)
	if res.status == statusError {
		return results
	}

	// Step 3: Spreadsheet accessible (reuses previous result)
	res = result{
		label:  "Spreadsheet accessible",
		status: statusOK,
		detail: fmt.Sprintf("id: %s (%dms)", cfg.spreadsheetID, latency.Milliseconds()),
	}
	record(res)

	// Step 4: Tab existence
	values, resolvedName, res := checkSheetTabFound(ctx, svc, cfg.spreadsheetID, cfg.sheetName, spreadsheet)
	record(res)
	if res.status == statusError {
		return results
	}

	if cfg.onRows != nil {
		cfg.onRows(values.Values)
	}

	// Step 5: Schema
	testIDCol, disabledUntilCol, res := checkSchemaValid(values, resolvedName)
	record(res)
	if res.status == statusError {
		return results
	}

	// Step 6: Test IDs and date formats
	res = checkTestIDs(values, testIDCol)
	record(res)

	res = checkDateFormats(values, disabledUntilCol)
	record(res)

	today := time.Now().UTC().Truncate(24 * time.Hour)
	if cfg.maxExpiredDays > 0 {
		cutoff := today.AddDate(0, 0, -cfg.maxExpiredDays).Format(time.DateOnly)
		record(checkRows(values, "Stale dates", fmt.Sprintf("expired more than %d days ago", cfg.maxExpiredDays), disabledUntilCol,
			func(date string) bool { return isDate(date) && date < cutoff }))
	}
	if cfg.maxDisabledDays > 0 {
		limit := today.AddDate(0, 0, cfg.maxDisabledDays).Format(time.DateOnly)
		record(checkRows(values, "Quarantine length", fmt.Sprintf("disabled more than %d days ahead", cfg.maxDisabledDays), disabledUntilCol,
			func(date string) bool { return isDate(date) && date > limit }))
	}
	if cfg.knownIDs != nil {
		record(checkRows(values, "Orphans", "not in the test list", testIDCol,
			func(id string) bool { return !cfg.knownIDs[normalizeTestID(id)] }))
	}

	// Step 7: Write permission
	res = result{label: "Write permission", status: statusSkip, detail: "not checked (use --check-write for sync mode)"}
	if cfg.checkWrite {
		res = checkWritePermission(ctx, svc, cfg.spreadsheetID)
	}
	record(res)

	// Step 8: Reference sheets
	if len(cfg.referenceSheets) > 0 {
		refResults := checkReferenceSheets(ctx, svc, cfg.spreadsheetID, cfg.referenceSheets, cfg.onRows)
		for _, r := range refResults {
			record(r)
		}
	}

	return results
}

func checkCredentials(cfg appConfig) ([]byte, result) {
	var raw []byte
	var err error

	switch {
	case cfg.credentialsPath != "":
		raw, err = os.ReadFile(cfg.credentialsPath)
	case cfg.credentialsB64 != "":
		raw, err = base64.StdEncoding.DecodeString(cfg.credentialsB64)
	default:
		return nil, result{
			label:  "Credentials parsed",
			status: statusError,
			detail: "no credentials provided (set GOOGLE_CREDS_B64 or SKIPPER_CREDENTIALS_FILE)",
		}
	}

	if err != nil {
		return nil, result{
			label:  "Credentials parsed",
			status: statusError,
			detail: err.Error(),
		}
	}

	// Extract client_email and verify service account type
	var sa struct {
		Type        string `json:"type"`
		ClientEmail string `json:"client_email"`
	}
	if err := json.Unmarshal(raw, &sa); err != nil {
		return nil, result{
			label:  "Credentials parsed",
			status: statusError,
			detail: "invalid JSON: " + err.Error(),
		}
	}

	if sa.Type != "service_account" {
		return nil, result{
			label:  "Credentials parsed",
			status: statusError,
			detail: fmt.Sprintf("expected type 'service_account', got %q", sa.Type),
		}
	}

	// Verify with Google
	verifyCtx, verifyCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer verifyCancel()
	if _, err := google.CredentialsFromJSON(verifyCtx, raw, sheetsReadOnlyScope); err != nil {
		return nil, result{
			label:  "Credentials parsed",
			status: statusError,
			detail: "invalid credentials: " + err.Error(),
		}
	}

	return raw, result{
		label:  "Credentials parsed",
		status: statusOK,
		detail: fmt.Sprintf("service account: %s", sa.ClientEmail),
	}
}

func buildSheetsService(ctx context.Context, credJSON []byte, scope string, extra ...option.ClientOption) (*sheets.Service, result) {
	creds, err := google.CredentialsFromJSON(ctx, credJSON, scope)
	if err != nil {
		return nil, result{
			label:  "Sheets API credentials",
			status: statusError,
			detail: err.Error(),
		}
	}

	svc, err := sheets.NewService(ctx, append([]option.ClientOption{option.WithCredentials(creds)}, extra...)...)
	if err != nil {
		return nil, result{
			label:  "Sheets API credentials",
			status: statusError,
			detail: "cannot create Sheets service: " + err.Error(),
		}
	}

	return svc, result{
		label:  "Sheets API credentials",
		status: statusOK,
		detail: "authenticated",
	}
}

func checkAPIReachable(ctx context.Context, svc *sheets.Service, spreadsheetID string) (*sheets.Spreadsheet, time.Duration, result) {
	start := time.Now()
	spreadsheet, err := svc.Spreadsheets.Get(spreadsheetID).
		Fields("spreadsheetId", "sheets").
		Context(ctx).
		Do()
	latency := time.Since(start)

	if err != nil {
		var gErr *googleapi.Error
		if errors.As(err, &gErr) {
			if gErr.Code == 403 || gErr.Code == 401 {
				return nil, latency, result{
					label:  "Sheets API reachable",
					status: statusError,
					detail: fmt.Sprintf("HTTP %d — check IAM permissions (%dms)", gErr.Code, latency.Milliseconds()),
				}
			}
			return nil, latency, result{
				label:  "Sheets API reachable",
				status: statusError,
				detail: fmt.Sprintf("HTTP %d (%dms)", gErr.Code, latency.Milliseconds()),
			}
		}
		return nil, latency, result{
			label:  "Sheets API reachable",
			status: statusError,
			detail: fmt.Sprintf("network error: %v", err),
		}
	}

	return spreadsheet, latency, result{
		label:  "Sheets API reachable",
		status: statusOK,
		detail: fmt.Sprintf("200 in %dms", latency.Milliseconds()),
	}
}

func checkSheetTabFound(ctx context.Context, svc *sheets.Service, spreadsheetID string, sheetName string, spreadsheet *sheets.Spreadsheet) (*sheets.ValueRange, string, result) {
	resolvedName := sheetName
	if resolvedName == "" && len(spreadsheet.Sheets) > 0 {
		resolvedName = spreadsheet.Sheets[0].Properties.Title
	}

	// Verify sheet exists
	found := false
	for _, s := range spreadsheet.Sheets {
		if s.Properties.Title == resolvedName {
			found = true
			break
		}
	}
	if !found {
		return nil, "", result{
			label:  "Sheet tab found",
			status: statusError,
			detail: fmt.Sprintf("tab %q not found", resolvedName),
		}
	}

	// Quote sheet name if needed
	quotedName := quoteSheetName(resolvedName)

	// Fetch values
	vr, err := svc.Spreadsheets.Values.Get(spreadsheetID, quotedName).
		Context(ctx).
		Do()
	if err != nil {
		return nil, "", result{
			label:  "Sheet tab found",
			status: statusError,
			detail: err.Error(),
		}
	}

	totalRows := len(vr.Values)
	return vr, resolvedName, result{
		label:  "Sheet tab found",
		status: statusOK,
		detail: fmt.Sprintf("%q, %d rows", resolvedName, totalRows),
	}
}

func quoteSheetName(name string) string {
	if strings.ContainsAny(name, " '") {
		return "'" + strings.ReplaceAll(name, "'", "''") + "'"
	}
	return name
}

func checkSchemaValid(vr *sheets.ValueRange, sheetName string) (int, int, result) {
	if len(vr.Values) == 0 {
		return -1, -1, result{
			label:  "Schema valid",
			status: statusError,
			detail: "sheet is empty",
		}
	}

	header := toStringSlice(vr.Values[0])
	testIDIdx := indexOf(header, "testId")
	disabledUntilIdx := indexOf(header, "disabledUntil")

	if testIDIdx < 0 || disabledUntilIdx < 0 {
		missing := []string{}
		if testIDIdx < 0 {
			missing = append(missing, "testId")
		}
		if disabledUntilIdx < 0 {
			missing = append(missing, "disabledUntil")
		}
		return -1, -1, result{
			label:  "Schema valid",
			status: statusError,
			detail: fmt.Sprintf("missing columns: %s", strings.Join(missing, ", ")),
		}
	}

	return testIDIdx, disabledUntilIdx, result{
		label:  "Schema valid",
		status: statusOK,
		detail: strings.Join(header, ", "),
	}
}

func checkTestIDs(vr *sheets.ValueRange, testIDCol int) result {
	const label = "Test IDs"
	if testIDCol < 0 {
		return result{label: label, status: statusSkip, detail: "testId column not found"}
	}

	firstRow := make(map[string]int)
	var warnings []string
	for i, row := range vr.Values {
		if i == 0 || testIDCol >= len(row) || row[testIDCol] == nil {
			continue
		}
		rowNum := i + 1
		raw := fmt.Sprint(row[testIDCol])
		id := strings.TrimSpace(raw)
		if id != raw {
			warnings = append(warnings, fmt.Sprintf("whitespace in row %d", rowNum))
		}
		if id == "" {
			continue
		}
		if first, seen := firstRow[id]; seen {
			warnings = append(warnings, fmt.Sprintf("row %d duplicates row %d", rowNum, first))
		} else {
			firstRow[id] = rowNum
		}
	}
	if len(warnings) > 0 {
		return result{label: label, status: statusWarn, detail: strings.Join(warnings, "; ")}
	}
	return result{label: label, status: statusOK, detail: "all valid"}
}

func checkDateFormats(vr *sheets.ValueRange, disabledUntilCol int) result {
	if disabledUntilCol == -1 {
		return result{
			label:  "Date formats",
			status: statusSkip,
			detail: "disabledUntil column not found",
		}
	}

	var badRows []int
	for i, row := range vr.Values[1:] {
		rowNum := i + 2 // 1-indexed; row 1 is header
		if disabledUntilCol >= len(row) {
			continue
		}

		val, _ := row[disabledUntilCol].(string)
		val = strings.TrimSpace(val)
		if val == "" {
			continue
		}

		if _, err := time.Parse("2006-01-02", val); err != nil {
			badRows = append(badRows, rowNum)
		}
	}

	if len(badRows) == 0 {
		return result{
			label:  "Date formats",
			status: statusOK,
			detail: "all valid",
		}
	}

	rowStrs := make([]string, len(badRows))
	for i, r := range badRows {
		rowStrs[i] = strconv.Itoa(r)
	}
	return result{
		label:  "Date formats",
		status: statusWarn,
		detail: fmt.Sprintf("%d invalid (rows %s — use YYYY-MM-DD)", len(badRows), strings.Join(rowStrs, ", ")),
	}
}

func checkWritePermission(ctx context.Context, svc *sheets.Service, spreadsheetID string) result {
	// Deleting metadata that does not exist needs editor access and changes nothing.
	req := &sheets.BatchUpdateSpreadsheetRequest{
		Requests: []*sheets.Request{{
			DeleteDeveloperMetadata: &sheets.DeleteDeveloperMetadataRequest{
				DataFilter: &sheets.DataFilter{
					DeveloperMetadataLookup: &sheets.DeveloperMetadataLookup{MetadataKey: "skipper-doctor-write-probe"},
				},
			},
		}},
	}
	_, err := svc.Spreadsheets.BatchUpdate(spreadsheetID, req).
		Context(ctx).
		Do()

	if err == nil {
		return result{
			label:  "Write permission",
			status: statusOK,
			detail: "editor role",
		}
	}

	var gErr *googleapi.Error
	if errors.As(err, &gErr) && gErr.Code == 403 {
		return result{
			label:  "Write permission",
			status: statusWarn,
			detail: "viewer role — sync mode will fail",
		}
	}

	return result{
		label:  "Write permission",
		status: statusWarn,
		detail: fmt.Sprintf("unexpected error: %v", err),
	}
}

func checkReferenceSheets(ctx context.Context, svc *sheets.Service, spreadsheetID string, names []string, onRows func([][]any)) []result {
	var results []result
	for _, name := range names {
		quotedName := quoteSheetName(name)
		vr, err := svc.Spreadsheets.Values.Get(spreadsheetID, quotedName).
			Context(ctx).
			Do()
		if err != nil {
			results = append(results, result{
				label:  fmt.Sprintf("Reference sheet %q", name),
				status: statusError,
				detail: err.Error(),
			})
			continue
		}

		if onRows != nil {
			onRows(vr.Values)
		}

		rowCount := len(vr.Values)
		results = append(results, result{
			label:  fmt.Sprintf("Reference sheet %q", name),
			status: statusOK,
			detail: fmt.Sprintf("%d rows", rowCount),
		})
	}
	return results
}

func colorize(s string, code int) string {
	if os.Getenv("NO_COLOR") != "" || os.Getenv("TERM") == "dumb" {
		return s
	}
	return fmt.Sprintf("\033[%dm%s\033[0m", code, s)
}

func printResult(r result) {
	var icon, label string
	switch r.status {
	case statusOK:
		icon = colorize("✓", colorGreen)
		label = colorize(r.label, colorGreen)
	case statusWarn:
		icon = colorize("⚠", colorYellow)
		label = colorize(r.label, colorYellow)
	case statusError:
		icon = colorize("✗", colorRed)
		label = colorize(r.label, colorRed)
	case statusSkip:
		icon = colorize("-", colorGray)
		label = colorize(r.label, colorGray)
	}
	fmt.Printf("  %s  %-36s %s\n", icon, label, r.detail)
}

func printSummary(results []result) {
	fmt.Println()
	var warnings, errors int
	for _, r := range results {
		if r.status == statusWarn {
			warnings++
		} else if r.status == statusError {
			errors++
		}
	}

	if warnings == 0 && errors == 0 {
		fmt.Println(colorize("All checks passed.", colorGreen))
	} else {
		total := warnings + errors
		fmt.Printf("%d %s found.\n", total, colorize("issues", colorYellow))
		if errors > 0 {
			fmt.Printf("  • %d error(s)\n", errors)
		}
		if warnings > 0 {
			fmt.Printf("  • %d warning(s) — fix before enabling sync mode\n", warnings)
		}
	}
	fmt.Println()
}

type suppressedTest struct {
	TestID        string `json:"testId"`
	DisabledUntil string `json:"disabledUntil"`
}

// suppressedTests mirrors the Skipper ports: a test is disabled through the whole
// disabledUntil day (UTC), and across sheets the latest date wins.
func suppressedTests(sheetRows [][][]any, today string) []suppressedTest {
	latest := make(map[string]suppressedTest)
	for _, rows := range sheetRows {
		if len(rows) == 0 {
			continue
		}
		header := toStringSlice(rows[0])
		for i := range header {
			header[i] = strings.TrimSpace(header[i])
		}
		idCol, dateCol := indexOf(header, "testId"), indexOf(header, "disabledUntil")
		if idCol < 0 || dateCol < 0 {
			continue
		}
		for _, row := range rows[1:] {
			if idCol >= len(row) || dateCol >= len(row) {
				continue
			}
			id := strings.TrimSpace(fmt.Sprint(row[idCol]))
			date := strings.TrimSpace(fmt.Sprint(row[dateCol]))
			if _, err := time.Parse(time.DateOnly, date); err != nil || id == "" || date < today {
				continue
			}
			key := normalizeTestID(id)
			if date > latest[key].DisabledUntil {
				latest[key] = suppressedTest{id, date}
			}
		}
	}
	list := make([]suppressedTest, 0, len(latest))
	for _, t := range latest {
		list = append(list, t)
	}
	slices.SortFunc(list, func(a, b suppressedTest) int {
		return cmp.Or(cmp.Compare(a.DisabledUntil, b.DisabledUntil), cmp.Compare(a.TestID, b.TestID))
	})
	return list
}

// normalizeTestID matches the Skipper ports: case and runs of whitespace are ignored.
func normalizeTestID(id string) string {
	return strings.ToLower(strings.Join(strings.Fields(id), " "))
}

func isDate(s string) bool {
	_, err := time.Parse(time.DateOnly, s)
	return err == nil
}

func readTestIDs(path string) (map[string]bool, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	ids := make(map[string]bool)
	for line := range strings.Lines(string(raw)) {
		if id := normalizeTestID(line); id != "" {
			ids[id] = true
		}
	}
	// An empty list would mark every row as orphan: more likely a broken export.
	if len(ids) == 0 {
		return nil, errors.New("no test IDs in " + path)
	}
	return ids, nil
}

// checkRows warns with the numbers of the rows whose non-empty cell in col matches.
func checkRows(vr *sheets.ValueRange, label, problem string, col int, bad func(string) bool) result {
	var rows []string
	for i, row := range vr.Values[1:] {
		if col >= len(row) || row[col] == nil {
			continue
		}
		if v := strings.TrimSpace(fmt.Sprint(row[col])); v != "" && bad(v) {
			rows = append(rows, strconv.Itoa(i+2))
		}
	}
	if len(rows) == 0 {
		return result{label: label, status: statusOK, detail: "none " + problem}
	}
	return result{label: label, status: statusWarn, detail: fmt.Sprintf("%d %s (rows %s)", len(rows), problem, strings.Join(rows, ", "))}
}

// writeJSONReport adds "suppressed" only when the caller asked for it (non-nil).
func writeJSONReport(w io.Writer, results []result, suppressed []suppressedTest) error {
	type check struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	report := struct {
		Checks     []check          `json:"checks"`
		Warnings   int              `json:"warnings"`
		Errors     int              `json:"errors"`
		Suppressed []suppressedTest `json:"suppressed,omitzero"`
	}{Checks: make([]check, 0, len(results)), Suppressed: suppressed}
	for _, r := range results {
		var state string
		switch r.status {
		case statusOK:
			state = "ok"
		case statusWarn:
			state = "warning"
			report.Warnings++
		case statusError:
			state = "error"
			report.Errors++
		case statusSkip:
			state = "skipped"
		}
		// Keep identifiers and raw diagnostics out of CI's JSON output.
		name := r.label
		if strings.HasPrefix(name, "Reference sheet ") {
			name = "Reference sheet"
		}
		report.Checks = append(report.Checks, check{Name: name, Status: state})
	}
	return json.NewEncoder(w).Encode(report)
}

func toStringSlice(row []any) []string {
	s := make([]string, len(row))
	for i, v := range row {
		if str, ok := v.(string); ok {
			s[i] = str
		} else {
			s[i] = fmt.Sprintf("%v", v)
		}
	}
	return s
}

func indexOf(header []string, col string) int {
	for i, h := range header {
		if h == col {
			return i
		}
	}
	return -1
}
