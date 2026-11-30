import json
import os
import re
import statistics
import subprocess
from pathlib import Path

root = Path(__file__).resolve().parent
workspace = root.parents[3]
baseline_dir = Path("/tmp/sub2-merge026-baseline-path").read_text().strip()
environment = dict(os.environ, GOMAXPROCS="2", GIN_MODE="release", GOEXPERIMENT="greenteagc,jsonv2", GOTOOLCHAIN="local")
candidates = json.loads((root / "performance-repeat-candidates.json").read_text())
pattern = re.compile(r"^(Benchmark\S+)-\d+\s+\d+\s+([\d.]+) ns/op\s+(?:[\d.]+ MB/s\s+)?([\d.]+) B/op\s+([\d.]+) allocs/op$")
results = {}
for round_number in range(1, 6):
    for index, candidate in enumerate(candidates):
        package = "apicompat" if candidate["suite"] == "apicompat" else "service"
        selector = "/".join("^" + re.escape(part) + "$" for part in candidate["name"].split("/"))
        for revision in ("baseline", "current"):
            prefix = revision
            if revision == "current" and package == "service":
                prefix = "protocol"
            binary = f"/tmp/sub2-merge026-{prefix}-{package}.test"
            source = Path(baseline_dir) if revision == "baseline" else workspace
            path = root / f"performance-repeat-{revision}-c{index}-r{round_number}.txt"
            print(f"Repeat {round_number}: {revision} {candidate['name']}", flush=True)
            with path.open("w") as stream:
                subprocess.run([binary, "-test.run=^$", f"-test.bench={selector}", "-test.benchmem", "-test.benchtime=1s", "-test.count=1"], cwd=source / "backend", env=environment, stdout=stream, stderr=subprocess.STDOUT, check=True)
            matches = [pattern.match(line.strip()) for line in path.read_text().splitlines()]
            values = [match for match in matches if match is not None]
            if len(values) != 1 or values[0].group(1) != candidate["name"]:
                raise ValueError(f"Unexpected benchmark selection: {path}")
            results.setdefault(index, {}).setdefault(revision, []).append(tuple(map(float, values[0].groups()[1:])))

summary = []
for index, candidate in enumerate(candidates):
    samples = results[index]
    baseline = [statistics.median(values) for values in zip(*samples["baseline"])]
    current = [statistics.median(values) for values in zip(*samples["current"])]
    changes = [(after / before - 1) * 100 if before else 0 for before, after in zip(baseline, current)]
    summary.append(dict(candidate, repeat_baseline=baseline, repeat_current=current, repeat_change_pct=changes, samples=samples))
(root / "performance-repeat-summary.json").write_text(json.dumps(summary, indent=2) + "\n")
print(json.dumps(summary, indent=2))
