#!/bin/sh
# A stand-in for a harness CLI in tests. It records how it was called, then replays a
# recorded output. Its directory holds outputs/<run>.out and an optional
# outputs/<run>.exit with the exit code, where <run> counts invocations from 1.
directory=$(cd "$(dirname "$0")" && pwd)
count=$(cat "$directory/count" 2>/dev/null || echo 0)
count=$((count + 1))
echo "$count" > "$directory/count"
printf '%s\n' "$@" > "$directory/arguments.$count"
env > "$directory/environment.$count"
pwd > "$directory/working-directory.$count"
cat > "$directory/stdin.$count"
if [ -f "$directory/outputs/$count.sleep" ]; then
	sleep "$(cat "$directory/outputs/$count.sleep")"
fi
if [ -f "$directory/outputs/$count.out" ]; then
	cat "$directory/outputs/$count.out"
fi
if [ -f "$directory/outputs/$count.err" ]; then
	cat "$directory/outputs/$count.err" >&2
fi
exit "$(cat "$directory/outputs/$count.exit" 2>/dev/null || echo 0)"
