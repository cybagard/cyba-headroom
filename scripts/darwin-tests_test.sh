#!/usr/bin/env bash
# Tests for scripts/darwin-tests.sh, in a throwaway repo root with a fake go
# and uname first on PATH. Runs on the host: make test-darwin-tests.
set -euo pipefail

src="$(cd "$(dirname "$0")" && pwd)/darwin-tests.sh"
fail=0

tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
root="$tmp/repo"
out="$root/bin/darwin-test"
mkdir -p "$tmp/fake" "$root/scripts" "$root/a/b" "$root/a_b" "$root/c"
cp "$src" "$root/scripts/darwin-tests.sh"

# The fake go lists $LIST and then exits $LIST_EXIT. It fails to compile the
# package $BROKEN, and writes no binary for $SILENT, as go test -c does for a
# package without test files. The binaries it writes fail in a directory with a file FAIL.
cat >"$tmp/fake/go" <<'GO'
#!/usr/bin/env bash
case "$1 $2" in
"list -m") echo example.com/m ;;
"list -f") printf '%s' "$LIST"; exit "$LIST_EXIT" ;;
"test -c")
	[[ $5 != "$BROKEN" ]] || { echo "$5: does not compile" >&2; exit 1; }
	[[ $5 != "$SILENT" ]] || exit 0
	printf '#!/bin/sh\ntest ! -e FAIL\n' >"$4"
	chmod +x "$4"
	;;
*) echo "fake go: unexpected: $*" >&2; exit 99 ;;
esac
GO
printf '#!/bin/sh\necho Darwin\n' >"$tmp/fake/uname"
chmod +x "$tmp/fake/go" "$tmp/fake/uname"
export PATH="$tmp/fake:$PATH"

good=$'example.com/m\nexample.com/m/a/b\nexample.com/m/c\n'
reset() { export LIST=$good LIST_EXIT=0 BROKEN='' SILENT=''; }

# script: run the script; sets code, and stdout and stderr in files.
script() {
	set +e
	"$root/scripts/darwin-tests.sh" "$@" >"$tmp/stdout" 2>"$tmp/stderr"
	code=$?
	set -e
}
bad() {
	echo "FAIL $1: exit $code, $2"
	sed 's/^/     | /' "$tmp/stdout" "$tmp/stderr"
	fail=1
}

# build_fails: the build exits non-zero with the script's own message, and
# leaves no packages file.
build_fails() {
	script build
	if [[ $code -eq 0 ]]; then bad "$1" "want non-zero"
	elif ! grep -q '^darwin-tests: ' "$tmp/stderr"; then bad "$1" "want a darwin-tests: message"
	elif [[ -e $out/packages ]]; then bad "$1" "but it left a packages file"
	else echo "ok   $1"; fi
}

# run_refuses: run exits non-zero with the script's own message, before it
# runs any package.
run_refuses() {
	script run
	if [[ $code -eq 0 ]]; then bad "$1" "want non-zero"
	elif ! grep -q '^darwin-tests: ' "$tmp/stderr"; then bad "$1" "want a darwin-tests: message"
	elif grep -qE '^(ok|FAIL) ' "$tmp/stdout"; then bad "$1" "but it ran packages first"
	else echo "ok   $1"; fi
}

# prints: name, exit code wanted, stdout wanted.
prints() {
	if [[ $code -ne $2 || $(<"$tmp/stdout") != "$3" ]]; then bad "$1" "want exit $2 and '$3'"
	else echo "ok   $1"; fi
}

reset; LIST='' LIST_EXIT=1
build_fails "build fails when go list fails"
reset; LIST=$'example.com/m\n' LIST_EXIT=1
build_fails "build fails when go list prints a partial list and then fails"
reset; LIST=''
build_fails "build fails when go list lists nothing"

reset; BROKEN=example.com/m/a/b
build_fails "build fails when a package does not compile"
reset; LIST+=$'example.com/m/a_b\n'
build_fails "build fails when two packages map to one binary name"
reset; SILENT=example.com/m/c
build_fails "build fails when a package gives no binary"

reset; script build
prints "a good build passes" 0 ""
script run
prints "a good run passes and prints how many packages ran" 0 \
	$'ok   .\nok   a/b\nok   c\ndarwin-tests: ran 3 packages'
touch "$root/a/b/FAIL"
script run
prints "a failing package fails run, and the rest still run" 1 \
	$'ok   .\nFAIL a/b\nok   c\ndarwin-tests: ran 3 packages'
rm "$root/a/b/FAIL"

rm "$out/c.test"
run_refuses "run fails when a listed binary is missing"
: >"$out/packages"
run_refuses "run fails when packages is empty"
rm "$out/packages"
run_refuses "run fails when packages is missing"

exit $fail
