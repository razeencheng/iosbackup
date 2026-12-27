#!/bin/bash
set -euo pipefail

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
ROOT_DIR="$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)"
CHECK_PR="$SCRIPT_DIR/check_pr.sh"
CI_WORKFLOW="$ROOT_DIR/.github/workflows/ci.yml"
I18N_TEST="$ROOT_DIR/internal/app/testdata/i18n.test.js"

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/iosbackup-check-pr-test.XXXXXX")"
trap 'rm -rf "$TMP_DIR"' EXIT HUP INT TERM

FAILURES="$TMP_DIR/failures"
: >"$FAILURES"

record_failure() {
	printf 'FAIL: %s\n' "$1" >>"$FAILURES"
}

extract_fn() {
	local name="$1"
	local out="$2"
	awk -v fn="${name}() {" '$0 == fn { in_fn=1 } in_fn { print } in_fn && $0 == "}" { exit }' "$CHECK_PR" >"$out"
}

# 1. Help and argument validation
if ! "$CHECK_PR" --help >"$TMP_DIR/help.out" 2>&1; then
	record_failure "--help exited non-zero"
fi
if ! grep -Fq -- '--fast' "$TMP_DIR/help.out"; then
	record_failure "--help output missing --fast documentation"
fi
if "$CHECK_PR" --unknown-flag >"$TMP_DIR/badflag.out" 2>&1; then
	record_failure "unknown option unexpectedly succeeded"
fi
if CHECK_PR_WEBSITE=invalid "$CHECK_PR" --fast >"$TMP_DIR/badenv.out" 2>&1; then
	record_failure "invalid CHECK_PR_WEBSITE unexpectedly succeeded"
fi

# 2. Strict release manifest contract (no unsafe sourcing/execution)
if ! grep -Fq 'read_release_manifest.sh' "$CHECK_PR"; then
	record_failure "check_pr.sh does not call scripts/read_release_manifest.sh"
fi
if ! grep -Fq 'release/manifest.env' "$CHECK_PR"; then
	record_failure "check_pr.sh does not reference release/manifest.env"
fi
for unsafe in 'include release/manifest.env' '. ./release/manifest.env' 'source release/manifest.env'; do
	if grep -Fq "$unsafe" "$CHECK_PR"; then
		record_failure "check_pr.sh contains forbidden manifest construct: $unsafe"
	fi
done

# 3. Node frontend test coverage:
#    Every internal/app/testdata/*.test.js must be covered either directly by
#    scripts/check_pr.sh OR via require('./<name>') inside i18n.test.js.
grep -Eo "node( --test)? internal/app/testdata/[A-Za-z0-9._-]+\.test\.js" "$CHECK_PR" | LC_ALL=C sort >"$TMP_DIR/check_pr_node_cmds"
grep -Eo "node( --test)? internal/app/testdata/[A-Za-z0-9._-]+\.test\.js" "$CI_WORKFLOW" | LC_ALL=C sort >"$TMP_DIR/ci_node_cmds"

if ! diff -u "$TMP_DIR/ci_node_cmds" "$TMP_DIR/check_pr_node_cmds" >"$TMP_DIR/node_cmd_diff"; then
	record_failure "Node test commands in check_pr.sh diverge from .github/workflows/ci.yml: $(tr '\n' ' ' <"$TMP_DIR/node_cmd_diff")"
fi

direct_count="$(wc -l <"$TMP_DIR/check_pr_node_cmds" | tr -d ' ')"
if [ "$direct_count" -ne 14 ]; then
	record_failure "expected 14 direct Node test invocations in check_pr.sh, found $direct_count"
fi

node_test_flag_count="$(grep -c '^node --test ' "$TMP_DIR/check_pr_node_cmds" || true)"
if [ "$node_test_flag_count" -ne 3 ]; then
	record_failure "expected 3 'node --test' invocations in check_pr.sh, found $node_test_flag_count"
fi

sed -E 's|^node( --test)? internal/app/testdata/||' "$TMP_DIR/check_pr_node_cmds" >"$TMP_DIR/covered_js"
grep -Eo "require\(['\"]\./[A-Za-z0-9._-]+\.test(\.js)?['\"]\)" "$I18N_TEST" \
	| sed -E "s|^require\(['\"]\./||; s|['\"]\)$||; s|\.js$||; s|$|.js|" >>"$TMP_DIR/covered_js"
LC_ALL=C sort -u "$TMP_DIR/covered_js" >"$TMP_DIR/covered_js_sorted"

(cd "$ROOT_DIR/internal/app/testdata" && ls -1 *.test.js | LC_ALL=C sort) >"$TMP_DIR/actual_js_sorted"

if ! diff -u "$TMP_DIR/actual_js_sorted" "$TMP_DIR/covered_js_sorted" >"$TMP_DIR/js_coverage_diff"; then
	record_failure "internal/app/testdata/*.test.js coverage mismatch (direct + i18n.test.js sub-tests): $(tr '\n' ' ' <"$TMP_DIR/js_coverage_diff")"
fi

# 4. Node >= 22.12 version comparator unit check
extract_fn node_meets_website_min_version "$TMP_DIR/version_fn.sh"
if [ ! -s "$TMP_DIR/version_fn.sh" ]; then
	record_failure "could not extract node_meets_website_min_version from check_pr.sh"
else
	for case_spec in \
		"v20.19.0:fail" \
		"v22.11.9:fail" \
		"v22.12.0:pass" \
		"v22.14.1:pass" \
		"v24.0.0:pass" \
		"v25.2.1:pass" \
		"invalid:fail"; do
		ver="${case_spec%%:*}"
		want="${case_spec#*:}"
		if bash -c '. "$1"; node_meets_website_min_version "$2"' _ "$TMP_DIR/version_fn.sh" "$ver"; then
			got=pass
		else
			got=fail
		fi
		if [ "$got" != "$want" ]; then
			record_failure "node_meets_website_min_version($ver) = $got, want $want"
		fi
	done
fi

# 5. Verify required CI steps are present in check_pr.sh
for marker in \
	'check_public_repo.sh' \
	'check_public_repo_test.sh' \
	'check_sensitive_content_test.sh' \
	'verify_licensing_test.sh' \
	'gofmt -l' \
	'go list -m all' \
	'go vet ./...' \
	'TestPackageDependencyDirection' \
	'TestAppPackageExportsOnlyRun' \
	'gencodes -dir internal/i18n -check' \
	'TestRealNotice' \
	'go test -count=1 ./...' \
	'go test -race -count=1 ./...' \
	'go test -race -count=1 ./cmd/iosbk-connector' \
	'windows/amd64 darwin/amd64 darwin/arm64 linux/amd64 linux/arm64' \
	'GOOS=linux GOARCH="$arch" CGO_ENABLED=0 go build -trimpath' \
	'ci_pinned="v1.8.0"' \
	'Docker Stage-1 C toolchain tests'; do
	if ! grep -Fq "$marker" "$CHECK_PR"; then
		record_failure "check_pr.sh missing required CI alignment marker: $marker"
	fi
done

# 6. Non-final command failures inside `if fn` must propagate (regression for bash set -e inside `if`)
extract_fn run_node_frontend_tests "$TMP_DIR/node_fn.sh"
extract_fn run_static_release_builds "$TMP_DIR/static_fn.sh"
extract_fn check_gofmt "$TMP_DIR/gofmt_fn.sh"
extract_fn check_no_real_notice_in_default_tests "$TMP_DIR/real_notice_fn.sh"

fake_node_bin="$TMP_DIR/fake-node-bin"
mkdir -p "$fake_node_bin"
cat >"$fake_node_bin/node" <<'EOF'
#!/bin/sh
case "$*" in
	*i18n.test.js*) exit 1 ;;
	*) exit 0 ;;
esac
EOF
chmod +x "$fake_node_bin/node"
if bash -c 'set -euo pipefail; ROOT_DIR="$1"; PATH="$2:$PATH"; . "$3"; if run_node_frontend_tests; then exit 0; else exit 1; fi' _ "$ROOT_DIR" "$fake_node_bin" "$TMP_DIR/node_fn.sh" >/dev/null 2>&1; then
	record_failure "run_node_frontend_tests passed even though the first Node test failed inside an if-condition"
fi

fake_go_bin="$TMP_DIR/fake-go-bin"
mkdir -p "$fake_go_bin"
cat >"$fake_go_bin/go" <<'EOF'
#!/bin/sh
if [ "$1" = "build" ] && [ "${GOARCH:-}" = "amd64" ]; then
	exit 1
fi
exit 0
EOF
chmod +x "$fake_go_bin/go"
if bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; IOSBK_VERSION="v1.0.0"; IOSBK_BUILD_DATE="2026-01-01"; IOSBK_SOURCE_URL="https://github.com/example/repo"; PATH="$3:$PATH"; . "$4"; if run_static_release_builds; then exit 0; else exit 1; fi' _ "$ROOT_DIR" "$TMP_DIR" "$fake_go_bin" "$TMP_DIR/static_fn.sh" >/dev/null 2>&1; then
	record_failure "run_static_release_builds passed even though amd64 build failed while arm64 succeeded"
fi

bad_gofmt_repo="$TMP_DIR/bad-gofmt-repo"
mkdir -p "$bad_gofmt_repo/cmd" "$bad_gofmt_repo/internal" "$bad_gofmt_repo/scripts" "$bad_gofmt_repo/packaging"
printf 'package broken\nfunc (\n' >"$bad_gofmt_repo/cmd/broken.go"
if bash -c 'set -euo pipefail; ROOT_DIR="$1"; . "$2"; if check_gofmt; then exit 0; else exit 1; fi' _ "$bad_gofmt_repo" "$TMP_DIR/gofmt_fn.sh" >/dev/null 2>&1; then
	record_failure "check_gofmt passed on Go file with syntax error"
fi

# 7. Real-notification isolation must fail (not SIGPIPE-pass) when TestRealNotice appears in a long test list
fake_list_bin="$TMP_DIR/fake-list-bin"
mkdir -p "$fake_list_bin"
cat >"$fake_list_bin/go" <<'EOF'
#!/bin/sh
printf 'TestRealNotice\n'
i=0
while [ "$i" -lt 4000 ]; do
	printf 'TestExtraPaddingLineNumber%05d\n' "$i"
	i=$((i + 1))
done
EOF
chmod +x "$fake_list_bin/go"
if bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; PATH="$3:$PATH"; . "$4"; if check_no_real_notice_in_default_tests; then exit 0; else exit 1; fi' _ "$ROOT_DIR" "$TMP_DIR" "$fake_list_bin" "$TMP_DIR/real_notice_fn.sh" >/dev/null 2>&1; then
	record_failure "check_no_real_notice_in_default_tests falsely passed when TestRealNotice was present in a long test list"
fi

fake_fail_go_bin="$TMP_DIR/fake-fail-go-bin"
mkdir -p "$fake_fail_go_bin"
cat >"$fake_fail_go_bin/go" <<'EOF'
#!/bin/sh
exit 1
EOF
chmod +x "$fake_fail_go_bin/go"
if bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; PATH="$3:$PATH"; . "$4"; if check_no_real_notice_in_default_tests; then exit 0; else exit 1; fi' _ "$ROOT_DIR" "$TMP_DIR" "$fake_fail_go_bin" "$TMP_DIR/real_notice_fn.sh" >/dev/null 2>&1; then
	record_failure "check_no_real_notice_in_default_tests falsely passed when go test -list failed"
fi

# 8. Clean export tree isolates git worktree .git file, untracked dist/, and preserves quoted/non-ASCII filenames
extract_fn export_clean_public_tree "$TMP_DIR/export_fn.sh"
if [ ! -s "$TMP_DIR/export_fn.sh" ]; then
	record_failure "could not extract export_clean_public_tree from check_pr.sh"
else
	main_repo="$TMP_DIR/main-repo"
	linked_wt="$TMP_DIR/linked-wt"
	exported="$TMP_DIR/exported-tree"
	mkdir -p "$main_repo"
	git -C "$main_repo" init -q --template=
	git -C "$main_repo" config user.email test@example.invalid
	git -C "$main_repo" config user.name 'Check PR Test'
	printf 'dist/\n' >"$main_repo/.gitignore"
	printf 'hello\n' >"$main_repo/README.md"
	git -C "$main_repo" add .gitignore README.md
	git -C "$main_repo" commit -qm init
	git -C "$main_repo" worktree add -q -b wt-branch "$linked_wt"
	mkdir -p "$linked_wt/dist" "$linked_wt/docs"
	printf 'ignored local artifact\n' >"$linked_wt/dist/report.html"
	printf 'untracked public file\n' >"$linked_wt/NEW_FILE.txt"
	printf 'quoted name\n' >"$linked_wt/docs/quarter \"Q1\".md"

	if ! bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; . "$3"; export_clean_public_tree "$4"' _ "$linked_wt" "$TMP_DIR" "$TMP_DIR/export_fn.sh" "$exported"; then
		record_failure "export_clean_public_tree failed on linked git worktree"
	else
		if [ -e "$exported/.git" ]; then
			record_failure "export_clean_public_tree leaked .git file from linked worktree"
		fi
		if [ -e "$exported/dist/report.html" ]; then
			record_failure "export_clean_public_tree leaked gitignored dist/ directory"
		fi
		if [ ! -f "$exported/README.md" ] || [ ! -f "$exported/NEW_FILE.txt" ] || [ ! -f "$exported/docs/quarter \"Q1\".md" ]; then
			record_failure "export_clean_public_tree omitted tracked, unignored, or quoted-filename working-tree files"
		fi
	fi
fi

# 9. detect_website_changes handles non-ASCII paths, renames out of docs/, invalid explicit base, and missing default base
extract_fn detect_website_changes "$TMP_DIR/website_fn.sh"
if [ ! -s "$TMP_DIR/website_fn.sh" ]; then
	record_failure "could not extract detect_website_changes from check_pr.sh"
else
	ws_repo="$TMP_DIR/ws-repo"
	mkdir -p "$ws_repo/.github/workflows" "$ws_repo/docs" "$ws_repo/website"
	git -C "$ws_repo" init -q --template= -b main
	git -C "$ws_repo" config user.email test@example.invalid
	git -C "$ws_repo" config user.name 'Check PR Test'
	printf 'base\n' >"$ws_repo/README.md"
	printf 'guide content\n' >"$ws_repo/docs/moved.md"
	git -C "$ws_repo" add README.md docs/moved.md
	git -C "$ws_repo" commit -qm init
	git -C "$ws_repo" checkout -q -b feature

	got="$(bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; CHECK_PR_BASE_REF="main"; . "$3"; detect_website_changes; printf "%s" "$WEBSITE_CHANGE_STATUS"' _ "$ws_repo" "$TMP_DIR" "$TMP_DIR/website_fn.sh")"
	if [ "$got" != "unchanged" ]; then
		record_failure "detect_website_changes on clean branch = $got, want unchanged"
	fi

	# Invalid explicit base must report invalid_base instead of silently unchanged
	got="$(bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; CHECK_PR_BASE_REF="nonexistent-ref"; . "$3"; detect_website_changes; printf "%s" "$WEBSITE_CHANGE_STATUS"' _ "$ws_repo" "$TMP_DIR" "$TMP_DIR/website_fn.sh")"
	if [ "$got" != "invalid_base" ]; then
		record_failure "detect_website_changes with invalid CHECK_PR_BASE_REF = $got, want invalid_base"
	fi

	# Non-ASCII file under docs/ must be detected
	printf '中文文档\n' >"$ws_repo/docs/中文.md"
	got="$(bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; CHECK_PR_BASE_REF="main"; . "$3"; detect_website_changes; printf "%s" "$WEBSITE_CHANGE_STATUS"' _ "$ws_repo" "$TMP_DIR" "$TMP_DIR/website_fn.sh")"
	if [ "$got" != "changed" ]; then
		record_failure "detect_website_changes missed non-ASCII path docs/中文.md (got $got)"
	fi
	rm -f "$ws_repo/docs/中文.md"

	# Moving a file out of docs/ must be detected even with rename detection
	git -C "$ws_repo" mv docs/moved.md moved-out.md
	git -C "$ws_repo" commit -qm "move doc out"
	got="$(bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; CHECK_PR_BASE_REF="main"; . "$3"; detect_website_changes; printf "%s" "$WEBSITE_CHANGE_STATUS"' _ "$ws_repo" "$TMP_DIR" "$TMP_DIR/website_fn.sh")"
	if [ "$got" != "changed" ]; then
		record_failure "detect_website_changes missed file moved out of docs/ (got $got)"
	fi

	# Trigger paths check
	git -C "$ws_repo" reset -q --hard main
	for trigger_path in \
		"docs/guide.md" \
		"website/astro.config.mjs" \
		".github/workflows/website.yml" \
		".github/workflows/website-deploy.yml"; do
		printf 'change\n' >"$ws_repo/$trigger_path"
		got="$(bash -c 'set -euo pipefail; ROOT_DIR="$1"; TMP_DIR="$2"; CHECK_PR_BASE_REF="main"; . "$3"; detect_website_changes; printf "%s" "$WEBSITE_CHANGE_STATUS"' _ "$ws_repo" "$TMP_DIR" "$TMP_DIR/website_fn.sh")"
		if [ "$got" != "changed" ]; then
			record_failure "detect_website_changes failed to match $trigger_path (got $got)"
		fi
		rm -f "$ws_repo/$trigger_path"
	done
fi

if [ -s "$FAILURES" ]; then
	cat "$FAILURES" >&2
	exit 1
fi

echo 'check-pr script self-tests passed'
