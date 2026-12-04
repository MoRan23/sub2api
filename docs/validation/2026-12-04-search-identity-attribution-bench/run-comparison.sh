#!/bin/sh
set -eu
bench_root=$1
: > "$bench_root/before.txt"
: > "$bench_root/after.txt"
for round in $(seq 1 10); do
  variants='before after'
  if [ $((round % 2)) -eq 0 ]; then
    variants='after before'
  fi
  for variant in $variants; do
    "$bench_root/service-$variant.test" -test.run '^$' -test.bench '^(BenchmarkDeepSeekAlphaExecuteSingleQuery|BenchmarkDeepSeekAlphaExecuteFourQueries|BenchmarkOpenAIIdentityVersion)$' -test.benchmem -test.benchtime 500ms -test.count 1 -test.cpu 4 >> "$bench_root/$variant.txt"
    "$bench_root/repository-$variant.test" -test.run '^$' -test.bench '^BenchmarkAttributionGroupMembership$' -test.benchmem -test.benchtime 500ms -test.count 1 -test.cpu 4 >> "$bench_root/$variant.txt"
  done
  printf 'Completed comparison round %s/10\n' "$round"
done
benchstat "$bench_root/before.txt" "$bench_root/after.txt" > "$bench_root/benchstat.txt"
cat "$bench_root/benchstat.txt"
