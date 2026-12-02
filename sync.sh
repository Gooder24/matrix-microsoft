#!/usr/bin/env bash
# For working from a machine without Go: copies this tree to asus and runs go there (`./sync.sh test ./...`).
set -eu
cd "$(dirname "$0")"
rsync -a --delete --exclude .git --exclude /matrix-microsoft ./ asus:build/matrix-microsoft/
ssh asus "cd ~/build/matrix-microsoft && PATH=\$HOME/sdk/go1.27.3/bin:\$PATH GOTOOLCHAIN=local GOFLAGS=-tags=sqlite_fts5 go $*"
rsync -a asus:build/matrix-microsoft/go.mod asus:build/matrix-microsoft/go.sum ./ 2>/dev/null || rsync -a asus:build/matrix-microsoft/go.mod ./
