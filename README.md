# Skipper Doctor

A CLI tool to validate your Skipper setup in one shot, before it goes anywhere near CI.

## Installation

Download a binary from [releases](https://github.com/get-skipper/doctor/releases) (each release lists `checksums.txt`), or build from source:

```bash
git clone https://github.com/get-skipper/doctor.git
cd doctor
go build ./...
./doctor --help
```

## Usage

Provide your credentials and spreadsheet ID via flags or env vars:

```bash
export SKIPPER_SPREADSHEET_ID="1Nbjf_..."
export GOOGLE_CREDS_B64="ey..."  # or SKIPPER_CREDENTIALS_FILE="path/to/sa.json"

doctor
```

Or:

```bash
doctor \
  --spreadsheet-id "1Nbjf_..." \
  --credentials "/path/to/service-account.json" \
  --sheet-name "E2E Tests" \
  --reference-sheets "Shared,Mobile"
```

Add `--list-suppressed` to `--json` to include the currently disabled tests as
`suppressed: [{testId, disabledUntil}]` (this puts test IDs in the output).

By default `doctor` asks for the read-only Sheets scope, so a **Viewer** share is
enough. Pass `--check-write` (on by default when `SKIPPER_MODE=sync`) to also
check editor access.

Optional policy checks on the main sheet, off by default:

- `--max-expired-days 30` warns about rows that expired more than 30 days ago.
- `--max-disabled-days 90` (or `SKIPPER_MAX_QUARANTINE_DAYS=90`) warns about rows disabled further ahead than that.
- `--test-ids ids.txt` (one test ID per line) warns about orphan rows that match no test.

For CI, run `doctor --json` with the same configuration. Standard output is one
JSON object with `checks` (an ordered array of check names and statuses), plus
`warnings` and `errors` counts. Statuses are `ok`, `warning`, `error` and
`skipped`. The JSON report omits free-form details and reference sheet names;
run the ordinary text report for interactive diagnosis.

## Checks

The doctor validates:

- **Credentials parsed** — service account JSON is valid and readable
- **Sheets API credentials** — Google auth succeeds
- **Sheets API reachable** — Google Sheets API responds with 200
- **Spreadsheet accessible** — the configured spreadsheet ID is accessible
- **Sheet tab found** — the configured sheet tab exists and has rows
- **Schema valid** — header row contains the required column names (`testId`, `disabledUntil`)
- **Test IDs** — warns about leading or trailing whitespace and duplicate non-empty `testId` values. IDs are compared case-sensitively after trimming. Warnings list row numbers, not IDs.
- **Date formats** — all `disabledUntil` values match `YYYY-MM-DD` (warns on invalid rows)
- **Write permission** — only with `--check-write` or `SKIPPER_MODE=sync`: the service account has editor role
- **Reference sheets** — any linked tabs are accessible

Exit code is **0** if all checks pass, **1** if any warning or error is found.

## Environment Variables

| Variable | Default | Purpose |
|---|---|---|
| `SKIPPER_SPREADSHEET_ID` | — | Spreadsheet ID (required) |
| `SKIPPER_CREDENTIALS_FILE` | — | Path to service account JSON (same name as the Skipper plugins) |
| `GOOGLE_CREDENTIALS_FILE` | — | Deprecated alias of `SKIPPER_CREDENTIALS_FILE`, read when that is unset |
| `GOOGLE_CREDS_B64` | — | Base64-encoded service account JSON (for CI) |
| `SKIPPER_SHEET_NAME` | — | Sheet name (optional, uses first sheet if empty) |
| `SKIPPER_REFERENCE_SHEETS` | — | Comma-separated reference sheet names (optional) |
| `SKIPPER_MAX_QUARANTINE_DAYS` | — | Default for `--max-disabled-days` |
| `SKIPPER_MODE` | — | `sync` turns on the write permission check |
| `NO_COLOR` | — | Disable colored output |

## GitHub Actions

Add a step to your CI workflow to validate the setup. Download the latest binary:

```yaml
- name: Download Doctor
  run: |
    VERSION=$(curl -s https://api.github.com/repos/get-skipper/doctor/releases/latest | grep tag_name | cut -d'"' -f4)
    ARCH=$(uname -m | sed -e s/x86_64/amd64/ -e s/aarch64/arm64/)
    curl -fL https://github.com/get-skipper/doctor/releases/download/${VERSION}/doctor-$(uname -s | tr '[:upper:]' '[:lower:]')-${ARCH} -o doctor
    chmod +x doctor

- name: Run Doctor
  env:
    SKIPPER_SPREADSHEET_ID: ${{ secrets.SKIPPER_SPREADSHEET_ID }}
    GOOGLE_CREDS_B64: ${{ secrets.GOOGLE_CREDS_B64 }}
  run: ./doctor
```

Store as GitHub secrets:

- `SKIPPER_SPREADSHEET_ID` — your Skipper spreadsheet ID
- `GOOGLE_CREDS_B64` — service account JSON, base64-encoded (`cat sa.json | base64 | pbcopy`)

The doctor exits with code **1** if any checks fail, failing the workflow. Fix warnings before enabling sync mode.

## License

MIT
