import csv
import json
import re
import statistics
from pathlib import Path

root = Path(__file__).resolve().parent
line_pattern = re.compile(r"^(Benchmark\S+)-\d+\s+\d+\s+([\d.]+) ns/op\s+(?:[\d.]+ MB/s\s+)?([\d.]+) B/op\s+([\d.]+) allocs/op$")
samples = {}
for path in sorted(root.glob("performance-*-r[123].txt")):
    parts = path.stem.split("-")
    if len(parts) != 4:
        continue
    revision, suite = parts[1:3]
    for line in path.read_text().splitlines():
        match = line_pattern.match(line.strip())
        if match is None:
            continue
        name, *values = match.groups()
        key = (suite, name)
        samples.setdefault(key, {}).setdefault(revision, []).append(tuple(map(float, values)))

def change(before, after):
    if before == 0:
        return 0.0 if after == 0 else float("inf")
    return (after / before - 1) * 100

rows = []
candidates = []
for (suite, name), revisions in sorted(samples.items()):
    for revision in ("baseline", "current"):
        if len(revisions.get(revision, [])) != 3:
            raise ValueError(f"{suite}/{name}: {revision} must have three samples")
    baseline = [statistics.median(values) for values in zip(*revisions["baseline"])]
    current = [statistics.median(values) for values in zip(*revisions["current"])]
    deltas = [change(before, after) for before, after in zip(baseline, current)]
    rows.append([suite, name, *baseline, *current, *deltas])
    if any(delta > 5 for delta in deltas):
        candidates.append({"suite": suite, "name": name, "baseline": baseline, "current": current, "delta_pct": deltas})

columns = ["suite", "benchmark", "baseline_ns_op", "baseline_B_op", "baseline_allocs_op", "current_ns_op", "current_B_op", "current_allocs_op", "time_change_pct", "bytes_change_pct", "allocs_change_pct"]
with (root / "performance-initial-medians.tsv").open("w", newline="") as stream:
    writer = csv.writer(stream, delimiter="\t")
    writer.writerow(columns)
    writer.writerows(rows)
(root / "performance-repeat-candidates.json").write_text(json.dumps(candidates, indent=2) + "\n")
repeat_path = root / "performance-repeat-summary.json"
if repeat_path.exists():
    repeats = {(entry["suite"], entry["name"]): entry for entry in json.loads(repeat_path.read_text())}
    final_rows = []
    for row in rows:
        repeated = repeats.get(tuple(row[:2]))
        if repeated is not None:
            final_rows.append([*row[:2], *repeated["repeat_baseline"], *repeated["repeat_current"], *repeated["repeat_change_pct"], 5, "1s", "targeted_repeat"])
            continue
        duration = "1x" if row[0] == "compact" else "300ms"
        final_rows.append([*row, 3, duration, "initial"])
    with (root / "performance-final-medians.tsv").open("w", newline="") as stream:
        writer = csv.writer(stream, delimiter="\t")
        writer.writerow([*columns, "samples_per_revision", "benchtime", "source"])
        writer.writerows(final_rows)
print(json.dumps({"paired_benchmarks": len(rows), "repeat_candidates": candidates}, indent=2))
