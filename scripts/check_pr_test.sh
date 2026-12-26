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

# Collect direct test files + sub-tests required by i18n.test.js
sed -E 's|^node( --test)? internal/app/testdata/||' "$TMP_DIR/check_pr_node_cmds" >"$TMP_DIR/covered_js"
grep -Eo "require\(['\"]\./[A-Za-z0-9._-]+\.test(\.js)?['\"]\)" "$I18N_TEST" \
	| sed -E "s|^require\(['\"]\./||; s|['\"]\)$||; s|\.js$||; s|$|.js|" >>"$TMP_DIR/covered_js"
LC_ALL=C sort -u "$TMP_DIR/covered_js" >"$TMP_DIR/covered_js_sorted"

(cd "$ROOT_DIR/internal/app/testdata" && ls -1 *.test.js | LC_ALL=C sort) >"$TMP_DIR/actual_js_sorted"

if ! diff -u "$TMP_DIR/actual_js_sorted" "$TMP_DIR/covered_js_sorted" >"$TMP_DIR/js_coverage_diff"; then
	record_failure "internal/app/testdata/*.test.js coverage mismatch (direct + i18n.test.js sub-tests): $(tr '\n' ' ' <"$TMP_DIR/js_coverage_diff")"
fi

# 4. Node >= 22.12 version comparator unit check (extracted from check_pr.sh)
awk '/^node_meets_website_min_version\(\) \{/,/^\}/' "$CHECK_PR" >"$TMP_DIR/version_fn.sh"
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
	'govulncheck@v1.8.0' \
	'Docker Stage-1 C toolchain tests'; do
	if ! grep -Fq "$marker" "$CHECK_PR"; then
		record_failure "check_pr.sh missing required CI alignment marker: $marker"
	fi
done

# 6. Verify clean export tree isolates git worktree .git file and untracked dist/
#    We test export_clean_public_tree directly against a temporary git repo with a
#    linked worktree and an ignored dist/ containing a fake local path.
awk '/^export_clean_public_tree\(\) \{/,/^\}/' "$CHECK_PR" >"$TMP_DIR/export_fn.sh"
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
	mkdir -p "$linked_wt/dist"
	printf 'ignored local artifact\n' >"$linked_wt/dist/report.html"
	printf 'untracked public file\n' >"$linked_wt/NEW_FILE.txt"

	if ! bash -c 'ROOT_DIR="$1"; . "$2"; export_clean_public_tree "$3"' _ "$linked_wt" "$TMP_DIR/export_fn.sh" "$exported"; then
		record_failure "export_clean_public_tree failed on linked git worktree"
	else
		if [ -e "$exported/.git" ]; then
			record_failure "export_clean_public_tree leaked .git file from linked worktree"
		fi
		if [ -e "$exported/dist/report.html" ]; then
			record_failure "export_clean_public_tree leaked gitignored dist/ directory"
		fi
		if [ ! -f "$exported/README.md" ] || [ ! -f "$exported/NEW_FILE.txt" ]; then
			record_failure "export_clean_public_tree omitted tracked or unignored working-tree files"
		fi
	fi
fi

# 7. Verify website_paths_changed matches website/, docs/, and both workflow files
awk '/^website_paths_changed\(\) \{/,/^\}/' "$CHECK_PR" >"$TMP_DIR/website_fn.sh"
if [ ! -s "$TMP_DIR/website_fn.sh" ]; then
	record_failure "could not extract website_paths_changed from check_pr.sh"
else
	ws_repo="$TMP_DIR/ws-repo"
	mkdir -p "$ws_repo/.github/workflows" "$ws_repo/docs" "$ws_repo/website"
	git -C "$ws_repo" init -q --template=
	git -C "$ws_repo" config user.email test@example.invalid
	git -C "$ws_repo" config user.name 'Check PR Test'
	printf 'base\n' >"$ws_repo/README.md"
	git -C "$ws_repo" add README.md
	git -C "$ws_repo" commit -qm init

	if bash -c 'ROOT_DIR="$1"; CHECK_PR_BASE_REF=""; . "$2"; website_paths_changed' _ "$ws_repo" "$TMP_DIR/website_fn.sh"; then
		record_failure "website_paths_changed unexpectedly matched clean repo"
	fi

	for trigger_path in \
		"docs/guide.md" \
		"website/astro.config.mjs" \
		".github/workflows/website.yml" \
		".github/workflows/website-deploy.yml"; do
		printf 'change\n' >"$ws_repo/$trigger_path"
		if ! bash -c 'ROOT_DIR="$1"; CHECK_PR_BASE_REF=""; . "$2"; website_paths_changed' _ "$ws_repo" "$TMP_DIR/website_fn.sh"; then
			record_failure "website_paths_changed failed to match $trigger_path"
		fi
		rm -f "$ws_repo/$trigger_path"
	done
fi

if [ -s "$FAILURES" ]; then
	cat "$FAILURES" >&2
	exit 1
fi

echo 'check-pr script self-tests passed'
