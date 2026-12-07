set -euo pipefail
export GOMAXPROCS=2
scratch=/mnt/c/Users/Admin/.fastctx/world/conversations/codex-dc3f94c0/scratch
for round in 1 2 3; do
  variants='baseline merged'
  if [ "$round" = 2 ]; then variants='merged baseline'; fi
  for variant in $variants; do
    "$scratch/repository-$variant.test" -test.run '^$' -test.bench '^(BenchmarkSchedulerCacheReadSharing|BenchmarkSchedulerCacheSharingModes)$/^(accounts_2000_groups_1|accounts_2000_groups_100_shared_100_warm)$' -test.benchtime 3s -test.benchmem -test.count 1 -test.timeout 10m > "$scratch/storage-perf-focused-$variant-r$round.txt" 2>&1
  done
done
