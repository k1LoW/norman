#!/bin/sh
# Model checks SharedClaims.tla, the claim protocol of a shared ledger, with TLC.
#
#   ./run.sh           servers.cfg and with-stop.cfg must pass
#   ./run.sh mutants   every broken variant must fail on servers.cfg
#   ./run.sh big       servers.cfg with three nodes and five claim commits
#   ./run.sh CFG       one config, with TLC's full output
set -eu
cd "$(dirname "$0")"

TLC_TOOL='http:tla2tools[url=https://github.com/tlaplus/tlaplus/releases/download/v1.7.4/tla2tools.jar,checksum=sha256:936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88]@1.7.4'
JAVA_TOOL='java@temurin-21'
mise install --quiet "$TLC_TOOL" "$JAVA_TOOL" >/dev/null
JAR="$(mise where "$TLC_TOOL")/tla2tools.jar"
JAVA="$(mise which java --tool "$JAVA_TOOL")"
WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

# tlc CFG writes TLC's output to $WORK/CFG.out and prints one verdict line.
tlc() {
	name="$(basename "$1" .cfg)"
	"$JAVA" -XX:+UseParallelGC -cp "$JAR" tlc2.TLC -workers auto -metadir "$WORK/$name.states" \
		-config "$1" SharedClaims.tla >"$WORK/$name.out" 2>&1 || true
	if grep -q '^Model checking completed. No error has been found.' "$WORK/$name.out"; then
		echo "$name: pass ($(grep -E '^[0-9]+ states generated' "$WORK/$name.out" | sed 's/, [0-9]* states left.*//'))"
	elif v="$(grep -E '^Error: Invariant .* is violated' "$WORK/$name.out")"; then
		echo "$name: ${v#Error: }"
	else
		echo "$name: TLC did not finish"
		cat "$WORK/$name.out"
		return 2
	fi
}

case "${1:-}" in
"")
	failed=0
	for c in servers with-stop; do
		r="$(tlc "$c.cfg")"
		echo "$r"
		case "$r" in *": pass "*) ;; *)
			sed -n '/^Error:/,$p' "$WORK/$c.out"
			failed=1
			;;
		esac
	done
	exit "$failed"
	;;
mutants)
	failed=0
	for cm in servers:no-still-queued servers:release-before-push servers:sweep-without-lock \
		with-stop:start-ignores-start-lock with-stop:start-on-any-claim \
		with-stop:stop-catches-up-to-stale-main with-stop:retry-without-claim \
		with-stop:own-by-issue with-stop:release-during-command with-stop:still-queued-gives-back \
		with-stop:give-back-after-commit; do
		c="${cm%%:*}" m="${cm#*:}"
		sed "s/Mutant = \"none\"/Mutant = \"$m\"/" "$c.cfg" >"$WORK/$m.cfg"
		r="$(tlc "$WORK/$m.cfg")"
		echo "$r"
		case "$r" in *"is violated"*) ;; *) failed=1 ;; esac
	done
	exit "$failed"
	;;
big)
	tlc big.cfg
	;;
*)
	tlc "$1" || true
	sed -n '/^Error:/,$p' "$WORK/$(basename "$1" .cfg).out"
	;;
esac
