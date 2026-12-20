#!/usr/bin/env bash
# Open a shell in a running container, chosen with fzf (sh when the image has no bash).
container=$(docker ps --format "{{.Names}}" | fzf --prompt="Choose a container > ")
if [[ -z "$container" ]]; then
	echo "Cancelled."
	exit 1
fi
docker exec -it "$container" sh -c 'command -v bash >/dev/null && exec bash || exec sh'
