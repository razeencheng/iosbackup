#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)"

FAST_MODE=0
CHECK_PR_WEBSITE="${CHECK_PR_WEBSITE:-auto}"
CHECK_PR_VULN="${CHECK_PR_VULN:-0}"
CHECK_PR_PUBLIC_TREE="${CHECK_PR_PUBLIC_TREE:-auto}"
CHECK_PR_BASE_REF="${CHECK_PR_BASE_REF:-}"
CHECK_PR_SKIP_SELF_TEST="${CHECK_PR_SKIP_SELF_TEST:-0}"
CHECK_PR_WEBSITE_INSTALL="${CHECK_PR_WEBSITE_INSTALL:-0}"

usage() {
	cat <<'EOF'
Usage: ./scripts/check_pr.sh [options]

Local pre-PR verification aligned with .github/workflows/ci.yml and website.yml.
Checks that require network access, container builds, or are disabled by flags
are explicitly reported as SKIPPED (reason).

Options:
  --fast                     Skip slower self-tests, full Go/race tests, and cross-builds
  --website                  Force website checks (equivalent to CHECK_PR_WEBSITE=1)
  --no-website               Skip website checks (equivalent to CHECK_PR_WEBSITE=0)
  --vuln                     Run govulncheck ./... (equivalent to CHECK_PR_VULN=1)
  --public-tree MODE         Public-tree check mode: auto (default), export, or worktree
  -h, --help                 Show this help message

Environment variables:
  CHECK_PR_WEBSITE=auto|1|0  Run website checks when website/docs/workflow files changed (default: auto)
  CHECK_PR_WEBSITE_INSTALL=1 Allow running 'npm --prefix website ci' if node_modules is absent (network)
  CHECK_PR_VULN=0|1          Run govulncheck ./... when set to 1 (default: 0)
  CHECK_PR_PUBLIC_TREE       auto|export|worktree (default: auto)
  CHECK_PR_BASE_REF          Git ref used to detect changed website/docs files in auto mode
EOF
}

while [ "$#" -gt 0 ]; do
	case "$1" in
	--fast)
		FAST_MODE=1
		shift
		;;
	--website)
		CHECK_PR_WEBSITE=1
		shift
		;;
	--no-website)
		CHECK_PR_WEBSITE=0
		shift
		;;
	--vuln)
		CHECK_PR_VULN=1
		shift
		;;
	--public-tree)
		if [ "$#" -lt 2 ]; then
			printf 'error: --public-tree requires an argument (auto|export|worktree)\n' >&2
			exit 2
		fi
		CHECK_PR_PUBLIC_TREE="$2"
		shift 2
		;;
	-h|--help)
		usage
		exit 0
		;;
	*)
		printf 'error: unknown option: %s\n' "$1" >&2
		usage >&2
		exit 2
		;;
	esac
done

case "$CHECK_PR_WEBSITE" in
auto|1|0) ;;
*)
	printf 'error: CHECK_PR_WEBSITE must be auto, 1, or 0 (got %q)\n' "$CHECK_PR_WEBSITE" >&2
	exit 2
	;;
esac

case "$CHECK_PR_VULN" in
0|1) ;;
*)
	printf 'error: CHECK_PR_VULN must be 0 or 1 (got %q)\n' "$CHECK_PR_VULN" >&2
	exit 2
	;;
esac

case "$CHECK_PR_PUBLIC_TREE" in
auto|export|worktree) ;;
*)
	printf 'error: CHECK_PR_PUBLIC_TREE must be auto, export, or worktree (got %q)\n' "$CHECK_PR_PUBLIC_TREE" >&2
	exit 2
	;;
esac

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/iosbackup-check-pr.XXXXXX")"
cleanup() {
	if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
		rm -rf "$TMP_DIR"
	fi
}
trap cleanup EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

PASS_COUNT=0
FAIL_COUNT=0
SKIP_COUNT=0
FAILED_ITEMS=()
SKIPPED_ITEMS=()
LAST_STEP_PASSED=0

record_pass() {
	local name="$1"
	PASS_COUNT=$((PASS_COUNT + 1))
	LAST_STEP_PASSED=1
	printf '[PASS] %s\n' "$name"
}

record_fail() {
	local name="$1"
	local fix_hint="$2"
	FAIL_COUNT=$((FAIL_COUNT + 1))
	LAST_STEP_PASSED=0
	FAILED_ITEMS+=("${name} | fix: ${fix_hint}")
	printf '[FAIL] %s\n' "$name" >&2
	printf '       fix: %s\n' "$fix_hint" >&2
}

record_skip() {
	local name="$1"
	local reason="$2"
	SKIP_COUNT=$((SKIP_COUNT + 1))
	SKIPPED_ITEMS+=("${name}: ${reason}")
	printf '[SKIPPED] %s (%s)\n' "$name" "$reason"
}

run_step() {
	local name="$1"
	local fix_hint="$2"
	shift 2
	printf '\n==> %s\n' "$name"
	if "$@"; then
		record_pass "$name"
	else
		record_fail "$name" "$fix_hint"
	fi
}

export_clean_public_tree() {
	local dest="$1"
	local list_file="$TMP_DIR/public-export-paths.nul"
	mkdir -p "$dest" || return 1
	git -C "$ROOT_DIR" ls-files -z --cached --others --exclude-standard >"$list_file" || return 1
	local rel src
	while IFS= read -r -d '' rel; do
		[ -n "$rel" ] || continue
		src="$ROOT_DIR/$rel"
		if [ ! -e "$src" ] && [ ! -L "$src" ]; then
			continue
		fi
		mkdir -p "$dest/$(dirname -- "$rel")" || return 1
		cp -pP "$src" "$dest/$rel" || return 1
	done <"$list_file"
}

run_public_repo_gate() {
	local target_dir="$ROOT_DIR"
	local use_export=0
	case "$CHECK_PR_PUBLIC_TREE" in
	export)
		use_export=1
		;;
	worktree)
		use_export=0
		;;
	auto)
		if git -C "$ROOT_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
			use_export=1
		fi
		;;
	esac

	if [ "$use_export" -eq 1 ]; then
		target_dir="$TMP_DIR/public-export"
		export_clean_public_tree "$target_dir" || return 1
	fi

	# Prebuild the matcher once so check_public_repo.sh runs quickly without
	# rebuilding it in a cold temporary GOCACHE on every local invocation.
	if [ -z "${IOSBK_SENSITIVE_MATCHER:-}" ]; then
		go build -trimpath -o "$TMP_DIR/sensitive-content-matcher" "$ROOT_DIR/scripts/sensitive_content_matcher.go" || return 1
		IOSBK_SENSITIVE_MATCHER="$TMP_DIR/sensitive-content-matcher" \
			"$ROOT_DIR/scripts/check_public_repo.sh" --directory "$target_dir" || return 1
	else
		"$ROOT_DIR/scripts/check_public_repo.sh" --directory "$target_dir" || return 1
	fi
}

IOSBK_VERSION=""
IOSBK_BUILD_DATE=""
IOSBK_SOURCE_URL=""

load_release_manifest() {
	local reader="$ROOT_DIR/scripts/read_release_manifest.sh"
	local manifest="$ROOT_DIR/release/manifest.env"
	"$reader" "$manifest" >/dev/null || return 1
	IOSBK_VERSION="$("$reader" "$manifest" IOSBK_VERSION)" || return 1
	IOSBK_BUILD_DATE="$("$reader" "$manifest" IOSBK_BUILD_DATE)" || return 1
	IOSBK_SOURCE_URL="$("$reader" "$manifest" IOSBK_SOURCE_URL)" || return 1
	test -n "$IOSBK_VERSION" || return 1
	test -n "$IOSBK_BUILD_DATE" || return 1
	test -n "$IOSBK_SOURCE_URL" || return 1
}

check_gofmt() {
	local unformatted
	if ! unformatted="$(cd "$ROOT_DIR" && find cmd internal scripts packaging -type f -name '*.go' -exec gofmt -l {} +)"; then
		return 1
	fi
	if [ -n "$unformatted" ]; then
		printf 'Unformatted Go files:\n%s\n' "$unformatted" >&2
		return 1
	fi
}

check_stdlib_only() {
	local mods
	if ! mods="$(cd "$ROOT_DIR" && go list -m all)"; then
		return 1
	fi
	if [ "$mods" != "iosbackup" ]; then
		printf 'Expected only module "iosbackup", got:\n%s\n' "$mods" >&2
		return 1
	fi
}

check_go_vet() {
	(cd "$ROOT_DIR" && go vet ./...)
}

check_architecture_guards() {
	(cd "$ROOT_DIR" && go test -count=1 -run '^TestPackageDependencyDirection$|^TestAppPackageExportsOnlyRun$' ./internal/app)
}

check_gencodes() {
	(cd "$ROOT_DIR" && go run ./internal/i18n/cmd/gencodes -dir internal/i18n -check)
}

check_no_real_notice_in_default_tests() {
	local list_file="$TMP_DIR/default-tests.list"
	if ! (cd "$ROOT_DIR" && go test -list . ./...) >"$list_file"; then
		printf 'Failed to enumerate default Go tests\n' >&2
		return 1
	fi
	if grep -Fxq 'TestRealNotice' "$list_file"; then
		printf 'TestRealNotice must not be in the default test set\n' >&2
		return 1
	fi
}

# Exact 14 Node frontend test invocations aligned with .github/workflows/ci.yml
# and scripts/run_tests.sh (preserving the 3 node --test invocations; i18n.test.js
# internally requires 5 additional sub-test modules).
run_node_frontend_tests() {
	if ! command -v node >/dev/null 2>&1; then
		printf 'node is required to run frontend tests\n' >&2
		return 1
	fi
	local rc=0
	(
		cd "$ROOT_DIR" || exit 1
		node internal/app/testdata/i18n.test.js || rc=1
		node internal/app/testdata/backup-browser.test.js || rc=1
		node internal/app/testdata/backup-jobs.test.js || rc=1
		node --test internal/app/testdata/backup-jobs-persistence.test.js || rc=1
		node internal/app/testdata/backup-progress.test.js || rc=1
		node internal/app/testdata/backup-control-ui.test.js || rc=1
		node --test internal/app/testdata/connector-session.test.js || rc=1
		node internal/app/testdata/backup-checks.test.js || rc=1
		node --test internal/app/testdata/backup-check-card.test.js || rc=1
		node internal/app/testdata/backup-history.test.js || rc=1
		node internal/app/testdata/history-ui.test.js || rc=1
		node internal/app/testdata/backup-console.test.js || rc=1
		node internal/app/testdata/term-hints.test.js || rc=1
		node internal/app/testdata/theme.test.js || rc=1
		exit "$rc"
	)
}

run_go_unit_tests() {
	(cd "$ROOT_DIR" && go test -count=1 ./...)
}

run_go_race_tests() {
	(cd "$ROOT_DIR" && go test -race -count=1 ./...)
}

run_connector_race_tests() {
	(cd "$ROOT_DIR" && go test -race -count=1 ./cmd/iosbk-connector)
}

run_connector_cross_builds() {
	test -n "$IOSBK_VERSION" || return 1
	local target os arch ext rc=0
	for target in windows/amd64 darwin/amd64 darwin/arm64 linux/amd64 linux/arm64; do
		os="${target%/*}"
		arch="${target#*/}"
		ext=""
		if [ "$os" = "windows" ]; then
			ext=".exe"
		fi
		(
			cd "$ROOT_DIR" || exit 1
			CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
				-ldflags="-w -s -X main.version=$IOSBK_VERSION" \
				-o "$TMP_DIR/iosbk-connector-${os}-${arch}${ext}" ./cmd/iosbk-connector
		) || rc=1
	done
	return "$rc"
}

run_static_release_builds() {
	test -n "$IOSBK_VERSION" || return 1
	test -n "$IOSBK_BUILD_DATE" || return 1
	test -n "$IOSBK_SOURCE_URL" || return 1
	local commit arch rc=0
	commit="$(git -C "$ROOT_DIR" rev-parse HEAD 2>/dev/null || printf 'local-dev')"
	test -n "$commit" || return 1
	for arch in amd64 arm64; do
		(
			cd "$ROOT_DIR" || exit 1
			GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath \
				-ldflags="-X iosbackup/internal/buildinfo.Version=$IOSBK_VERSION -X iosbackup/internal/buildinfo.BuildDate=$IOSBK_BUILD_DATE -X iosbackup/internal/buildinfo.Commit=$commit -X iosbackup/internal/buildinfo.SourceURL=$IOSBK_SOURCE_URL" \
				-o "$TMP_DIR/iosbackup-linux-$arch" ./cmd/iosbackup
		) || rc=1
	done
	return "$rc"
}

node_meets_website_min_version() {
	local raw="$1"
	local cleaned major minor
	cleaned="${raw#v}"
	major="${cleaned%%.*}"
	minor="${cleaned#*.}"
	minor="${minor%%.*}"
	case "$major:$minor" in
	''|*[!0-9:]*|*:) return 1 ;;
	esac
	if [ "$major" -gt 22 ]; then
		return 0
	fi
	if [ "$major" -eq 22 ] && [ "$minor" -ge 12 ]; then
		return 0
	fi
	return 1
}

# Sets WEBSITE_CHANGE_STATUS to one of:
#   changed       - matching website/docs/workflow files changed
#   unchanged     - base comparison succeeded and no matching files changed
#   invalid_base  - explicit CHECK_PR_BASE_REF failed to resolve or has no merge-base
#   unknown_base  - not a git worktree or no default base ref/merge-base available
WEBSITE_CHANGE_STATUS=""
WEBSITE_CHANGE_DETAIL=""

detect_website_changes() {
	WEBSITE_CHANGE_STATUS="unknown_base"
	WEBSITE_CHANGE_DETAIL=""
	if ! git -C "$ROOT_DIR" rev-parse --is-inside-work-tree >/dev/null 2>&1; then
		WEBSITE_CHANGE_DETAIL="not a Git worktree"
		return 0
	fi

	local base_ref="$CHECK_PR_BASE_REF"
	local explicit_base=0
	local merge_base=""
	if [ -n "$base_ref" ]; then
		explicit_base=1
		if ! git -C "$ROOT_DIR" rev-parse --verify --quiet "$base_ref^{commit}" >/dev/null 2>&1; then
			WEBSITE_CHANGE_STATUS="invalid_base"
			WEBSITE_CHANGE_DETAIL="CHECK_PR_BASE_REF '$base_ref' could not be resolved to a commit"
			return 0
		fi
		if ! merge_base="$(git -C "$ROOT_DIR" merge-base "$base_ref" HEAD 2>/dev/null)"; then
			WEBSITE_CHANGE_STATUS="invalid_base"
			WEBSITE_CHANGE_DETAIL="no merge-base found between CHECK_PR_BASE_REF '$base_ref' and HEAD"
			return 0
		fi
	else
		local candidate
		for candidate in github/main origin/main main; do
			if git -C "$ROOT_DIR" rev-parse --verify --quiet "$candidate^{commit}" >/dev/null 2>&1; then
				if merge_base="$(git -C "$ROOT_DIR" merge-base "$candidate" HEAD 2>/dev/null)"; then
					base_ref="$candidate"
					break
				fi
			fi
		done
	fi

	local wt_out unt_out base_out
	wt_out="$TMP_DIR/website-wt-diff.nul"
	unt_out="$TMP_DIR/website-untracked.nul"
	base_out="$TMP_DIR/website-base-diff.nul"
	: >"$wt_out"
	: >"$unt_out"
	: >"$base_out"

	git -C "$ROOT_DIR" diff --no-renames --name-only -z HEAD -- \
		website docs .github/workflows/website.yml .github/workflows/website-deploy.yml >"$wt_out" 2>/dev/null || true
	git -C "$ROOT_DIR" ls-files --others --exclude-standard -z -- \
		website docs .github/workflows/website.yml .github/workflows/website-deploy.yml >"$unt_out" 2>/dev/null || true

	if [ -s "$wt_out" ] || [ -s "$unt_out" ]; then
		WEBSITE_CHANGE_STATUS="changed"
		return 0
	fi

	if [ -n "$merge_base" ]; then
		git -C "$ROOT_DIR" diff --no-renames --name-only -z "$merge_base" -- \
			website docs .github/workflows/website.yml .github/workflows/website-deploy.yml >"$base_out" 2>/dev/null || true
		if [ -s "$base_out" ]; then
			WEBSITE_CHANGE_STATUS="changed"
			return 0
		fi
		WEBSITE_CHANGE_STATUS="unchanged"
		return 0
	fi

	if [ "$explicit_base" -eq 0 ]; then
		WEBSITE_CHANGE_STATUS="unknown_base"
		WEBSITE_CHANGE_DETAIL="unable to determine merge-base against github/main, origin/main, or main"
	fi
}

run_website_checks() {
	local name="Website checks (website.yml)"
	if [ "$CHECK_PR_WEBSITE" = "0" ]; then
		record_skip "$name" "disabled via CHECK_PR_WEBSITE=0"
		return 0
	fi
	if [ "$CHECK_PR_WEBSITE" = "auto" ] && [ "$FAST_MODE" -eq 1 ]; then
		record_skip "$name" "--fast mode; set CHECK_PR_WEBSITE=1 to force"
		return 0
	fi
	if [ "$CHECK_PR_WEBSITE" = "auto" ]; then
		detect_website_changes
		case "$WEBSITE_CHANGE_STATUS" in
		unchanged)
			record_skip "$name" "no changes under website/, docs/, or website workflows"
			return 0
			;;
		invalid_base)
			record_fail "$name" "$WEBSITE_CHANGE_DETAIL; fix CHECK_PR_BASE_REF or set CHECK_PR_WEBSITE=1|0"
			return 0
			;;
		unknown_base)
			printf 'Note: %s; conservatively checking website prerequisites\n' "$WEBSITE_CHANGE_DETAIL"
			;;
		changed)
			;;
		esac
	fi

	if ! command -v node >/dev/null 2>&1; then
		if [ "$CHECK_PR_WEBSITE" = "auto" ]; then
			record_skip "$name" "node not found; website checks require Node >= 22.12.0"
			return 0
		fi
		record_fail "$name" "Install Node >= 22.12.0 and npm, then rerun with CHECK_PR_WEBSITE=1"
		return 0
	fi
	local node_ver
	node_ver="$(node -v 2>/dev/null || true)"
	if ! node_meets_website_min_version "$node_ver"; then
		if [ "$CHECK_PR_WEBSITE" = "auto" ]; then
			record_skip "$name" "Node $node_ver is older than required >= 22.12.0"
			return 0
		fi
		record_fail "$name" "Upgrade Node to >= 22.12.0 (current: ${node_ver:-unknown})"
		return 0
	fi
	if ! command -v npm >/dev/null 2>&1; then
		if [ "$CHECK_PR_WEBSITE" = "auto" ]; then
			record_skip "$name" "npm not found"
			return 0
		fi
		record_fail "$name" "Install npm (Node >= 22.12.0) and rerun"
		return 0
	fi

	if [ ! -d "$ROOT_DIR/website/node_modules" ]; then
		if [ "$CHECK_PR_WEBSITE_INSTALL" = "1" ]; then
			printf '\n==> Installing website dependencies (npm --prefix website ci)\n'
			if ! (cd "$ROOT_DIR" && npm --prefix website ci); then
				record_fail "$name" "npm --prefix website ci failed (requires network)"
				return 0
			fi
		elif [ "$CHECK_PR_WEBSITE" = "auto" ]; then
			if [ "$WEBSITE_CHANGE_STATUS" = "unknown_base" ]; then
				record_skip "$name" "$WEBSITE_CHANGE_DETAIL and website/node_modules missing (set CHECK_PR_BASE_REF or install website deps)"
			else
				record_skip "$name" "website/node_modules missing (npm ci requires network and replaces node_modules; run 'npm --prefix website ci' online first)"
			fi
			return 0
		else
			record_fail "$name" "website/node_modules missing; run 'npm --prefix website ci' online first (or set CHECK_PR_WEBSITE_INSTALL=1)"
			return 0
		fi
	fi

	run_step "$name" "npm --prefix website test && npm --prefix website run build" \
		bash -c 'cd "$1" && npm --prefix website test && npm --prefix website run build' _ "$ROOT_DIR"
}

run_vuln_check() {
	local ci_pinned="v1.8.0"
	local name="Vulnerability scan (govulncheck@${ci_pinned})"
	if [ "$CHECK_PR_VULN" != "1" ]; then
		record_skip "$name" "requires network/govulncheck@${ci_pinned}; set CHECK_PR_VULN=1 to enable"
		return 0
	fi
	if ! command -v govulncheck >/dev/null 2>&1; then
		record_fail "$name" "go install golang.org/x/vuln/cmd/govulncheck@${ci_pinned} && CHECK_PR_VULN=1 ./scripts/check_pr.sh"
		return 0
	fi
	local detected_ver
	detected_ver="$(govulncheck -version 2>&1 | sed -n 's/.*\(v[0-9][0-9]*\.[0-9][0-9]*\.[0-9][0-9]*[^[:space:]]*\).*/\1/p' | head -n 1)"
	if [ -n "$detected_ver" ] && [ "$detected_ver" != "$ci_pinned" ]; then
		printf 'Warning: local govulncheck version is %s, while .github/workflows/ci.yml pins %s\n' "$detected_ver" "$ci_pinned" >&2
		name="Vulnerability scan (govulncheck@${detected_ver}; CI pins ${ci_pinned})"
	elif [ -z "$detected_ver" ]; then
		printf 'Warning: could not detect local govulncheck version; .github/workflows/ci.yml pins %s\n' "$ci_pinned" >&2
		name="Vulnerability scan (govulncheck; CI pins ${ci_pinned})"
	fi
	run_step "$name" "Review govulncheck findings and update toolchain/dependencies" \
		bash -c 'cd "$1" && govulncheck ./...' _ "$ROOT_DIR"
}

printf 'iosbackup pre-PR verification (mode: %s)\n' "$([ "$FAST_MODE" -eq 1 ] && printf 'fast' || printf 'full')"

# 1. Public repository policy & licensing
# Note: check_public_repo.sh internally invokes check_sensitive_content.sh,
# read_release_manifest_test.sh, verify_licensing.sh, and collect_cargo_licenses_test.sh.
run_step \
	"Public repository policy & licensing (check_public_repo.sh incl. manifest test, verify_licensing.sh, cargo licenses test)" \
	"Inspect check_public_repo.sh output and fix policy, sensitive-content, or license issues" \
	run_public_repo_gate

# 2. Shell gate self-tests (not executed inside check_public_repo.sh)
if [ "$FAST_MODE" -eq 1 ]; then
	record_skip "Public policy self-test (check_public_repo_test.sh)" "--fast mode"
	record_skip "Sensitive-content scanner self-test (check_sensitive_content_test.sh)" "--fast mode"
	record_skip "License verification self-test (verify_licensing_test.sh)" "--fast mode"
	record_skip "PR gate script self-test (check_pr_test.sh)" "--fast mode"
else
	run_step "Public policy self-test (check_public_repo_test.sh)" \
		"./scripts/check_public_repo_test.sh" \
		"$ROOT_DIR/scripts/check_public_repo_test.sh"
	run_step "Sensitive-content scanner self-test (check_sensitive_content_test.sh)" \
		"./scripts/check_sensitive_content_test.sh" \
		"$ROOT_DIR/scripts/check_sensitive_content_test.sh"
	run_step "License verification self-test (verify_licensing_test.sh)" \
		"./scripts/verify_licensing_test.sh" \
		"$ROOT_DIR/scripts/verify_licensing_test.sh"
	if [ "$CHECK_PR_SKIP_SELF_TEST" = "1" ]; then
		record_skip "PR gate script self-test (check_pr_test.sh)" "CHECK_PR_SKIP_SELF_TEST=1"
	else
		run_step "PR gate script self-test (check_pr_test.sh)" \
			"./scripts/check_pr_test.sh" \
			"$ROOT_DIR/scripts/check_pr_test.sh"
	fi
fi

# 3. Release manifest strict metadata read
run_step "Release manifest strict validation (read_release_manifest.sh)" \
	"./scripts/read_release_manifest.sh release/manifest.env" \
	load_release_manifest

# 4. Go formatting, stdlib-only, vet, architecture, generated i18n, default offline tests guard
run_step "Go formatting (gofmt -l cmd internal scripts packaging)" \
	"gofmt -w cmd internal scripts packaging" \
	check_gofmt
run_step "Standard-library-only Go module (go list -m all)" \
	"Remove third-party dependencies from go.mod so 'go list -m all' prints only iosbackup" \
	check_stdlib_only
run_step "Go vet (go vet ./...)" \
	"go vet ./..." \
	check_go_vet
run_step "Architecture guards (TestPackageDependencyDirection + TestAppPackageExportsOnlyRun)" \
	"go test -count=1 -run '^TestPackageDependencyDirection$|^TestAppPackageExportsOnlyRun$' ./internal/app" \
	check_architecture_guards
run_step "Generated API message constants (gencodes -check)" \
	"go generate ./internal/i18n" \
	check_gencodes
run_step "Default test set excludes TestRealNotice" \
	"Ensure TestRealNotice remains behind //go:build integration" \
	check_no_real_notice_in_default_tests
DEFAULT_TESTS_ISOLATED="$LAST_STEP_PASSED"

# 5. 14 Node frontend tests
run_step "Node frontend behavior & i18n tests (14 commands)" \
	"Run the failing node command from internal/app/testdata/" \
	run_node_frontend_tests

# 6. Go full tests, race tests, connector tests & cross-platform builds
if [ "$FAST_MODE" -eq 1 ]; then
	record_skip "Go unit tests (go test -count=1 ./...)" "--fast mode"
	record_skip "Go race tests (go test -race -count=1 ./...)" "--fast mode"
	record_skip "Connector race tests (go test -race -count=1 ./cmd/iosbk-connector)" "--fast mode"
	record_skip "Connector 5-platform builds (win/mac/linux amd64+arm64)" "--fast mode"
	record_skip "Static Linux release builds (amd64 + arm64)" "--fast mode"
else
	if [ "$DEFAULT_TESTS_ISOLATED" -ne 1 ]; then
		record_skip "Go unit tests (go test -count=1 ./...)" "blocked because TestRealNotice isolation check failed"
		record_skip "Go race tests (go test -race -count=1 ./...)" "blocked because TestRealNotice isolation check failed"
		record_skip "Connector race tests (go test -race -count=1 ./cmd/iosbk-connector)" "blocked because TestRealNotice isolation check failed"
	else
		run_step "Go unit tests (go test -count=1 ./...)" \
			"go test -count=1 ./..." \
			run_go_unit_tests
		run_step "Go race tests (go test -race -count=1 ./...)" \
			"go test -race -count=1 ./..." \
			run_go_race_tests
		run_step "Connector race tests (go test -race -count=1 ./cmd/iosbk-connector)" \
			"go test -race -count=1 ./cmd/iosbk-connector" \
			run_connector_race_tests
	fi
	run_step "Connector 5-platform builds (win/mac/linux amd64+arm64)" \
		"Verify CGO_ENABLED=0 cross-compilation for ./cmd/iosbk-connector" \
		run_connector_cross_builds
	run_step "Static Linux release builds (amd64 + arm64 with manifest ldflags)" \
		"Verify CGO_ENABLED=0 GOOS=linux GOARCH=amd64|arm64 go build ./cmd/iosbackup" \
		run_static_release_builds
fi

# 7. Website checks (auto/1/0)
run_website_checks

# 8. Optional / CI-only checks explicitly surfaced as SKIPPED when not run
run_vuln_check
record_skip "Docker Stage-1 C toolchain tests & multi-arch image build" \
	"requires Docker/Buildx; run 'make build' or container CI separately"

printf '\n============================================================\n'
printf 'check-pr summary: %d passed, %d failed, %d skipped\n' "$PASS_COUNT" "$FAIL_COUNT" "$SKIP_COUNT"
if [ "$SKIP_COUNT" -gt 0 ]; then
	printf 'Skipped checks:\n'
	for item in "${SKIPPED_ITEMS[@]}"; do
		printf '  - SKIPPED: %s\n' "$item"
	done
fi
if [ "$FAIL_COUNT" -gt 0 ]; then
	printf 'Failed checks:\n' >&2
	for item in "${FAILED_ITEMS[@]}"; do
		printf '  - FAILED: %s\n' "$item" >&2
	done
	exit 1
fi
printf 'All executed local PR checks passed.\n'
