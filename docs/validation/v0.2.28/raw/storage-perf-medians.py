import json
import pathlib
import statistics
import sys

scratch = pathlib.Path(__file__).parent
prefix = sys.argv[1] if len(sys.argv) > 1 else 'storage-perf'
samples = {}
for variant in ('baseline', 'merged'):
    for round_number in (1, 2, 3):
        for line in (scratch / f'{prefix}-{variant}-r{round_number}.txt').read_text().splitlines():
            if not line.startswith('Benchmark'):
                continue
            values = line.split()
            name = values[0].rsplit('-', 1)[0]
            metrics = {values[index + 1]: float(values[index]) for index in range(2, len(values) - 1, 2)}
            samples.setdefault(name, {}).setdefault(variant, []).append(metrics)
result = {}
for name, variants in samples.items():
    result[name] = {}
    for variant, rounds in variants.items():
        assert len(rounds) == 3, (name, variant, len(rounds))
        result[name][variant] = {metric: statistics.median(round[metric] for round in rounds) for metric in rounds[0]}
    baseline = result[name]['baseline']
    merged = result[name]['merged']
    result[name]['change_percent'] = {metric: (merged[metric] / value - 1) * 100 for metric, value in baseline.items() if value}
(scratch / f'{prefix}-medians.json').write_text(json.dumps(result, indent=2) + '\n')
print('| Case | Baseline ns/op | Merged ns/op | Change | Baseline B/op | Merged B/op | Baseline allocs/op | Merged allocs/op |')
print('| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |')
for name, entry in result.items():
    baseline, merged = entry['baseline'], entry['merged']
    print(f"| {name.removeprefix('BenchmarkSchedulerCache')} | {baseline['ns/op']:,.0f} | {merged['ns/op']:,.0f} | {entry['change_percent']['ns/op']:+.1f}% | {baseline['B/op']:,.0f} | {merged['B/op']:,.0f} | {baseline['allocs/op']:,.0f} | {merged['allocs/op']:,.0f} |")
