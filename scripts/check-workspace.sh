#!/bin/sh
# Run against sibling checkouts without changing any repository's module pins.
set -eu
root=$(CDPATH='' cd -P -- "$(dirname -- "$0")/../.." && pwd -P)
work=$(mktemp -d "${TMPDIR:-/tmp}/gatework-cli.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM

modules="expect netops net-connector baseline fabric firemon swtele wireless bam-cli netops-cli motor"
(
    cd "$work"
    unset GOWORK
    set --
    for name in $modules net-mcp; do
        test -f "$root/$name/go.mod" || { echo "Missing $root/$name/go.mod" >&2; exit 1; }
        set -- "$@" "$root/$name"
    done
    go work init "$@"
)
export GOWORK="$work/go.work"
# go -C can retain a logical PWD when the target is the current module.
# Both invocation paths must agree with the physical paths in go.work.
cd -P .
if [ "$#" -gt 0 ]; then
    "$@"
    exit
fi
for name in $modules; do
    echo "Testing $name"
    go -C "$root/$name" test -mod=readonly -race -shuffle=on -count=1 ./...
done
go -C "$root/net-mcp" build -mod=readonly -o /dev/null ./...
