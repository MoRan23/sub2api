set -euo pipefail
export GOMAXPROCS=2
scratch=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch
for round in 1 2 3; do
  variants='baseline merged'
  if [ "$round" = 2 ]; then variants='merged baseline'; fi
  for variant in $variants; do
    "$scratch/repository-$variant.test" -test.run '^$' -test.bench '^BenchmarkSchedulerCache(ReadSharing|SharingModes|WriteChanges)$' -test.benchtime 1s -test.benchmem -test.count 1 -test.timeout 20m > "$scratch/storage-perf-$variant-r$round.txt" 2>&1
  done
done
