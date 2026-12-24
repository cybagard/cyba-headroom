#!/usr/bin/env bash
# Cross-compiled darwin test binaries: build them in the devcontainer, run them
# on any Mac (the host or a Tart VM) without a Go toolchain there.
#   darwin-tests.sh build        compile into bin/darwin-test/ (run in the devcontainer)
#   darwin-tests.sh run [root]   run them from the repo at root (default: this repo)
set -euo pipefail

root=${2:-$(cd "$(dirname "$0")/.." && pwd)}
out=bin/darwin-test
name() { [[ $1 == . ]] && echo root.test || echo "${1//\//_}.test"; }
die() { echo "darwin-tests: $1" >&2; exit 1; }

case ${1:-} in
build)
	cd "$root"
	rm -rf "$out" && mkdir -p "$out"
	mod=$(go list -m) || die "go list -m failed"
	# Not in the for list: there, set -e ignores a go list failure.
	pkgs=$(go list -f '{{if or .TestGoFiles .XTestGoFiles}}{{.ImportPath}}{{end}}' ./...) || die "go list failed"
	[[ -n $pkgs ]] || die "go list found no packages with tests"
	for pkg in $pkgs; do
		rel=.
		[[ $pkg == "$mod" ]] || rel=${pkg#"$mod"/}
		GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go test -c -o "$out/$(name "$rel")" "$pkg" || die "$rel does not compile"
		echo "$rel" >>"$out/packages.tmp"
	done
	want=$(($(wc -l <<<"$pkgs")))
	listed=$(($(wc -l <"$out/packages.tmp")))
	bins=$(($(find "$out" -name '*.test' | wc -l)))
	[[ $listed -eq $want && $bins -eq $want ]] ||
		die "go list reported $want packages, but $listed are listed and $bins have a binary"
	# Last and whole: a failed or partial build leaves no packages file.
	mv "$out/packages.tmp" "$out/packages"
	;;
run)
	[[ $(uname -s) == Darwin ]] || { echo "darwin-tests: run needs macOS" >&2; exit 2; }
	[[ -s $root/$out/packages ]] || die "$out/packages is missing or empty; build first"
	rels=$(<"$root/$out/packages")
	for rel in $rels; do
		[[ -f $root/$out/$(name "$rel") ]] || die "$rel is listed but has no binary; build again"
	done
	fail=0 ran=0
	log=$(mktemp)
	trap 'rm -f "$log"' EXIT
	for rel in $rels; do
		# Run from the package dir, as go test does, so testdata paths resolve.
		if (cd "$root/$rel" && "$root/$out/$(name "$rel")" -test.count=1 </dev/null >"$log" 2>&1); then
			echo "ok   $rel"
		else
			echo "FAIL $rel"; cat "$log"; fail=1
		fi
		ran=$((ran + 1))
	done
	echo "darwin-tests: ran $ran packages"
	exit $fail
	;;
*)
	echo "usage: $0 build | run [root]" >&2; exit 2
	;;
esac
