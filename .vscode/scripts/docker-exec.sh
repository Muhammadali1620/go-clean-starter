#!/usr/bin/env bash
# Run one command in a running container, chosen with fzf.
container=$(docker ps --format "{{.Names}}" | fzf --prompt="Choose a container > ")
if [[ -z "$container" ]]; then
	echo "Cancelled."
	exit 1
fi
read -r -p "Command: " cmd
if [[ -z "$cmd" ]]; then
	echo "Cancelled."
	exit 1
fi
# The command is split into words as typed (no shell inside the container).
read -r -a words <<<"$cmd"
docker exec -it "$container" "${words[@]}"
