#!/bin/sh
# Build self-contained release archives after make webui-build webui-verify.
set -eu

: "${RELEASE_TAG:?RELEASE_TAG is required}"
# Git may lengthen a short hash to disambiguate commits.
if ! expr "$RELEASE_TAG" : 'v[0-9]\{8\}-[0-9a-f]\{7,64\}$' >/dev/null; then
	echo 'error: expected RELEASE_TAG in vYYYYMMDD-<short commit> format' >&2
	exit 1
fi

# Refuse to mix new archives with stale artifacts from an earlier run.
mkdir release
work_dir=$(mktemp -d)
trap 'rm -rf "$work_dir"' EXIT HUP INT TERM

for target_os in linux darwin windows; do
	for target_arch in amd64 arm64; do
		name="bqagent_${RELEASE_TAG}_${target_os}_${target_arch}"
		stage="$work_dir/$name"
		mkdir "$stage"
		binary=bqagent
		if [ "$target_os" = windows ]; then binary=bqagent.exe; fi
		CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" \
			go build -trimpath -ldflags "-s -w -X bqagent/internal/version.build=$RELEASE_TAG" -o "$stage/$binary" ./cmd/agent
		cp README.md README_CN.md "$stage/"
		if [ "$target_os" = windows ]; then
			archive="$PWD/release/$name.zip"
			(cd "$stage" && zip -q "$archive" "$binary" README.md README_CN.md)
		else
			COPYFILE_DISABLE=1 tar -czf "release/$name.tar.gz" -C "$stage" "$binary" README.md README_CN.md
		fi
	done
done

(cd release && shasum -a 256 ./*.tar.gz ./*.zip > SHA256SUMS)
