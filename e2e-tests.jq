# input: none
# output: { image: { testName: { cmd: [ test, command ], inner: boolean } } }
# (a test is timed from outside, container startup and all, unless it is "inner", in which case it prints how many milliseconds it took)
def tests:
	# a command which runs "$script" in a container and prints how long that took
	def timed($script):
		[ "bash", "-ec", "start=${EPOCHREALTIME//[!0-9]/}\n\($script)\nend=${EPOCHREALTIME//[!0-9]/}\necho $(( (end - start) / 1000 ))" ]
	;
	reduce (
		# image, a large file to read, a file of the image's to modify, and a directory tree of its to delete
		[ "bash", "/usr/local/bin/bash", "/bin/busybox", "/usr/local" ],
		[ "golang", "/usr/local/go/bin/go", "/usr/local/go/bin/go", "/usr/local/go" ],
		empty
	) as [ $img, $binary, $modify, $tree ] ({};
		.[$img] = (
			reduce (
				[ "echo", "hello" ],

				"find / -xdev -type f | wc -l",

				# counting lines has to read every byte, where GNU wc answers "-c" from the file's size
				[ "wc", "-l", $binary ],

				empty
			) as $cmd ({};
				.[$cmd | if type == "array" then join(" ") else . end] = {
					cmd: ($cmd | if type == "array" then . else [ "sh", "-c", . ] end),
				}
			)
			# writing takes little time next to starting a container, so these are timed from inside, which leaves startup out
			| reduce (
				[ "write 128 MiB", "dd if=/dev/zero of=/bench bs=1M count=128 status=none" ],
				[ "create 2000 files", "mkdir /bench; for (( i = 0; i < 2000; i++ )); do echo $i > /bench/$i; done" ],
				# changing or deleting what came with the image is where a copy-on-write layer has to do the most work
				[ "append to \($modify)", "echo >> \($modify)" ],
				[ "rm -rf \($tree)", "rm -rf \($tree)" ],
				empty
			) as [ $name, $script ] (.;
				.[$name] = {
					cmd: timed($script),
					inner: true,
				}
			)
		)
	)
;

# input: `tests` output
# output: shell code (string)
def shell:
	to_entries
	| [
		[
			"exec 3>&2 # copy stderr to fd 3 so we can default 'timed command' output to fd 3 but overwrite it for timings without losing fd 2 for normal error output",
			"_time() { local start end; start=$(date +%s%N); ( \"$@\" ) >&3; end=$(date +%s%N); echo \"$(( (end - start) / 1000000 ))\"; }",
			"export ms=0 # will now stay exported for future jq runs, even after modification",
			@sh "json=\(.[].value = { msPull: 0, msFirstRun: 0, msTest: {} } | from_entries + { du: { total: 0 } } | tojson)",
			"docker run --rm hello-world > /dev/null # warm up dockerd, containerd, and runc, so that the first image measured does not pay for it",
			empty
		]
		| join("\n")
	] + map(
		.key as $img
		| .value

		| [
			@sh "export img=\($img)",
			@sh "ms=$(_time docker pull \($img))",
			"json=$(jq <<<\"$json\" --compact-output '.[env.img].msPull = env.ms')",

			# the first run of an image is timed by itself, since it is the one with anything left to do which only needs doing once
			@sh "ms=$(_time docker run --rm \($img) echo hello 3> /dev/null)",
			"json=$(jq <<<\"$json\" --compact-output '.[env.img].msFirstRun = env.ms')",

			(
				to_entries[]
				| .key as $test
				| .value
				| ([ "docker", "run", "--rm", $img, .cmd[] | @sh ] | join(" ")) as $dockerRun
				| [
					@sh "export test=\($test)",

					"\($dockerRun) > /dev/null # throwaway run to warm caches",

					"total=0 count=10",
					"for (( i = 0; i < count; i++ )); do",
					if .inner then "\tms=$(\($dockerRun))" else "\tms=$(_time \($dockerRun) 3> /dev/null)" end,
					"\t(( total += ms )) || :",
					"done",
					"ms=$(( total / count ))",
					"json=$(jq <<<\"$json\" --compact-output '.[env.img].msTest[env.test] = env.ms')",

					empty
				]
				| join("\n")
			),

			empty
		]
		| join("\n\n")
	) + [
		"du=$(sudo du -bcsx /var/lib/containerd /var/lib/docker)",
		"export du",
		"jq <<<\"$json\" --tab '.du = (env.du | split(\"\\n\") | map(capture(\"^(?<value>.+)[[:space:]]+(?<key>.+)$\")) | from_entries)' | tee e2e-tests.json",

		empty
	]
	| join("\n\n")
;

# input: { "title": { e2e-tests.json }, "title": { e2e-tests.json }, ... ]
# output: markdown string
def summary:
	# input: [ [ ... ], [ ... ], ... ]
	# output: markdown table as a string
	def markdown_table:
		map(map(
			# https://stackoverflow.com/a/43070960/433558
			gsub("[|]"; "\\|")
		))
		| (
			transpose
			| map(
				map(length)
				| max
			)
		) as $columns
		| map(
			[ $columns, . ]
			| transpose
			| map(
				.[0] as $width
				| .[1] // ""
				| . + (" " * ($width - length))
			)
			| "| " + join(" | ") + " |"
		)
		| join("\n")
	;

	def unique_unsorted:
		# https://unix.stackexchange.com/a/738744/153467
		reduce .[] as $a ([]; if IN(.[]; $a) then . else . += [$a] end)
	;

	# input: a table row, [ label, first, second ]
	# output: the row, with how many times the second the first is added on the end (blank where the second is under 10, and nothing added where either is unknown)
	def with_ratio:
		. + [
			(.[1] | tonumber?) as $first
			| (.[2] | tonumber?) as $second
			| if $second < 10 then "" else
				($first / $second * 10 | round) as $tenths
				| "\($tenths / 10 | floor).\($tenths % 10)×"
			end
		]
	;

	keys_unsorted as $keys

	| (
		[ .[] | keys_unsorted[] ]
		| unique_unsorted - [ "du" ]
	) as $images

	| [
		"## e2e: \($keys | join(" vs "))",
		"The write tests (`write`, `create`, `append`, and `rm`) are timed inside the container, so they leave its startup out.",
		"The first run comes straight after the pull.  Ratios are left blank where `\($keys[1])` is under 10 ms.",

		(
			$images[] as $image

			| (
				[ .[][$image]?.msTest | keys_unsorted[] ]
				| unique_unsorted
			) as $tests

			| (
				"### \($image)",

				(
					[
						[ "", $keys[], ($keys | join(" / ")) ],
						[ "---", ($keys[] | "---:"), "---:" ],
						([ "pull (ms)", .[$keys[]][$image].msPull // "unk" ] | with_ratio),
						([ "first `echo hello` (ms)", .[$keys[]][$image].msFirstRun // "unk" ] | with_ratio),
						(
							$tests[] as $test
							| [ "avg `\($test)` ×10 (ms)", .[$keys[]][$image].msTest[$test] // "unk" ]
							| with_ratio
						),
						empty
					]
					| markdown_table
				),

				empty
			)
		),

		"### `du -bcsx`",
		(
			[
				[ "", $keys[], ($keys | join(" / ")) ],
				[ "---", ($keys[] | "---:"), "---:" ],
				(
					([ .[].du | keys_unsorted[] ] | unique_unsorted[]) as $path
					| [ { total: "total" }[$path] // "`\($path)`", .[$keys[]].du[$path] // "unk" ]
					| with_ratio
				),
				empty
			]
			| markdown_table
		),

		empty
	] | join("\n\n")
;
