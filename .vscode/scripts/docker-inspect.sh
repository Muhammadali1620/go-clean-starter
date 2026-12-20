#!/usr/bin/env bash
# Show the settings of a running container, chosen with fzf.
container=$(docker ps --format "{{.Names}}" | fzf --prompt="Choose a container > ")
if [[ -z "$container" ]]; then
	echo "Cancelled."
	exit 1
fi
docker inspect "$container"
