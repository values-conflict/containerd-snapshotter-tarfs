#!/usr/bin/env bash
set -Eeuo pipefail

# regenerates containerd-versions.json: the newest release of each containerd minor worth testing (and, as "rc", any prerelease newer than all of them), with the checksums that CI verifies its downloads against

dir="$(readlink -ve "$BASH_SOURCE")"
dir="$(dirname "$dir")"

# what upstream generates its own table of supported releases from
# https://github.com/containerd/containerd/blob/main/releases/support.toml
support="$(curl -fsSL https://raw.githubusercontent.com/containerd/containerd/main/releases/support.toml)"
supported="$(
	jq <<<"$support" --raw-input --slurp --compact-output '
		(now | strftime("%Y-%m-%d")) as $today
		# just enough TOML for a list of tables of simple "key = value" lines
		| split("[[release]]")[1:]
		| map(
			[ split("\n")[] | capture("^(?<key>version|end_of_life) = \"(?<value>[0-9.-]+)\"") ]
			| from_entries
			# (the only releases with no end of life date are ancient ones)
			| select(.end_of_life)
			# a bare "YYYY-MM" lasts through the end of that month, so give it a day which sorts after all of the real ones
			| select((.end_of_life | if length == 7 then . + "-32" else . end) > $today)
			| .version
		)
	'
)"
# upstream always supports something, so nothing means that the file no longer looks like this expects
jq <<<"$supported" --exit-status 'length > 0' > /dev/null

# https://github.com/containerd/containerd/releases
tags="$(git ls-remote --refs --tags https://github.com/containerd/containerd.git 'refs/tags/v*')"

# oldest minor first and any prerelease last, which is the order the file keeps and what its readers take "newest" to mean
versions="$(
	jq <<<"$tags" --raw-input --null-input --raw-output --argjson supported "$supported" '
		[
			inputs
			# releases, and the "-beta.0" and "-rc.1" sort of thing which leads up to them
			| capture("\trefs/tags/v(?<version>(?<x>[0-9]+)[.](?<y>[0-9]+)[.](?<z>[0-9]+)(-(?<pre>alpha|beta|rc)[.](?<n>[0-9]+))?)$")
			# a release sorts after every prerelease of the same version
			| .order = [ (.x, .y, .z | tonumber), ({ alpha: 0, beta: 1, rc: 2 }[.pre // ""] // 3), (.n // "0" | tonumber) ]
		]
		| (
			map(select(.pre == null))
			| group_by(.order[0:2])[]
			| max_by(.order)
			# (only what has been released, so not whatever upstream has merely planned)
			| select(.order[0:2] | join(".") | IN(
				$supported[],
				# edge cases, kept whether or not upstream still supports them, each with its excuse
				"1.7", # the oldest this project supports, if only on a best-effort basis
				"2.0", # predates "check_platform_supported", so needs its own "unpack_config"
				empty
			))
			| .version
		),
		# and a prerelease, but only while it is newer than every release
		(max_by(.order) | select(.pre) | .version)
	'
)"
[ -n "$versions" ]

json='{}'
for version in $versions; do
	echo "containerd: $version"

	arches='{}'
	for arch in amd64 arm64; do # "dpkg --print-architecture" names, which containerd happens to share
		url="https://github.com/containerd/containerd/releases/download/v$version/containerd-$version-linux-$arch.tar.gz"
		sha256="$(curl -fsSL "$url.sha256sum")"
		sha256="${sha256%% *}"
		arches="$(
			jq <<<"$arches" --arg arch "$arch" --arg url "$url" --arg sha256 "$sha256" '
				.[$arch] = { url: $url, sha256: $sha256 }
			'
		)"
	done

	json="$(
		jq <<<"$json" --arg version "$version" --argjson arches "$arches" '
			.[$version | if contains("-") then "rc" else split(".")[0:2] | join(".") end] = { version: $version, arches: $arches }
		'
	)"
done

jq <<<"$json" --tab . > "$dir/containerd-versions.json"
