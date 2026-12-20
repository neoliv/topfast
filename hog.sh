#!/bin/bash

# Mimic a poorly coded shell script that forks a lot of short lived commands.

if [ -z "${GOPATH:-}" ]; then
	echo "hog.sh: GOPATH is not set" >&2
	exit 1
fi

while true; do
	# Fork an awk+sed+tr+grep+wc for each .go file in $GOPATH
	IFS=':' read -r -a gopaths <<<"$GOPATH"
	for gp in "${gopaths[@]}"; do
		[ -d "$gp" ] || continue
		find "$gp" -iname "*.go" -print0 | while IFS= read -r -d '' file; do
			printf '%s\n' "$file" | awk '{print}' | sed 's/a/A/g' | tr '[A-Z]' '[a-z]' | grep -E '.*' | wc -c
		done
	done
done
