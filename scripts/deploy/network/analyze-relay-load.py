#!/usr/bin/env python3
"""Measure native relay slot pressure from chronological wsrelay or journalctl JSON lines."""

import argparse
import json
import math
import sys
from collections import Counter
from dataclasses import dataclass, field
from datetime import datetime, timezone


DEFAULT_HIGH_PERCENT = 85
# Maintenance runs every minute, with some scheduling jitter. Never infer a
# continuous high interval across a missing observation.
MAX_INTERVAL_SECONDS = 90
WAITS = ("6m", "10m", "1h", "6h", "24h", "72h", "96h")
ACTIVATIONS = ("first", "repeat")

# Only the deciding gate counts. The aggregate pool and admission counters
# overlap these, and must never contribute to a second refusal.
REFUSALS = (
    "sender_global", "public_sender", "resident_global", "share_actor",
    "receiver_global", "public_receiver", "control_global",
    "sender_source", "receiver_source", "control_source",
    "resident_anonymous_source", "resident_principal",
    "http_request", "attempt_rate",
)


@dataclass(frozen=True)
class Gate:
    used: str
    limit: str
    refusal: str
    configured_limits: tuple[str, ...] = ()

    def configuration(self, fields):
        return tuple(fields.get(key) for key in self.configured_limits or (self.limit,))


# An incoming tier competes with the entire pool, including owners. Public
# contribution has a separate, receiver-dependent ceiling.
GATES = {
    "sender": Gate("sender_connections", "sender_limit", "sender_global"),
    "sender_standard": Gate("sender_connections", "sender_standard_limit", "sender_global"),
    "sender_anonymous": Gate("sender_connections", "sender_anonymous_limit", "sender_global"),
    "public_sender": Gate("public_senders", "public_sender_threshold", "public_sender",
                          ("public_connection_limit", "public_sender_limit")),
    "resident": Gate("resident_shares", "resident_limit", "resident_global"),
    "resident_standard": Gate("resident_shares", "resident_standard_limit", "resident_global"),
    "resident_anonymous": Gate("resident_shares", "resident_anonymous_limit", "resident_global"),
}
IDLE_ANONYMOUS = "idle_anonymous_ge_6m"
IDLE_STANDARD = "idle_standard_ge_10m"
PROCESS_COUNTERS = {"completed_sessions", "wire_bytes", "forwarded_bytes"}
GAUGES = {IDLE_ANONYMOUS, IDLE_STANDARD} | {
    key for gate in GATES.values() for key in (gate.used, gate.limit, *gate.configured_limits)
}


def percentile(values, percent):
    ordered = sorted(values)
    return ordered[math.ceil(len(ordered) * percent / 100) - 1]


@dataclass
class Pressure:
    gate: Gate
    levels: list[float] = field(default_factory=list)
    configuration: tuple[int | None, ...] = ()
    limit_changes: int = 0
    zero_capacity: int = 0
    high_samples: int = 0
    high_seconds: float = 0
    longest_seconds: float = 0
    streak: float | None = None
    idle: list[tuple[int, int]] = field(default_factory=list)
    refusal_intervals: int = 0
    refusals: int = 0

    def observe(self, fields, high_percent, seconds, refusals):
        used, limit = fields.get(self.gate.used), fields.get(self.gate.limit)
        # Hot reload preserves process counters. Split a run on a capacity
        # change, but keep measuring when receivers use more public slots.
        configuration = self.gate.configuration(fields)
        if seconds and self.configuration != configuration:
            if None not in configuration and None not in self.configuration:
                self.limit_changes += 1
            self.streak = None
        self.configuration = configuration
        if used is None or not limit:
            # Receivers can leave no public capacity, even with zero senders.
            self.zero_capacity += limit == 0
            self.streak = None
            return
        self.levels.append(100 * used / limit)
        if 100 * used < high_percent * limit:
            self.streak = None
            return

        self.high_samples += 1
        anonymous = fields.get(IDLE_ANONYMOUS)
        standard = fields.get(IDLE_STANDARD)
        if anonymous is not None and standard is not None:
            self.idle.append((anonymous, standard))

        if self.streak is None or not seconds:
            self.streak = 0
            return
        self.streak += seconds
        self.high_seconds += seconds
        self.longest_seconds = max(self.longest_seconds, self.streak)
        # A delta spans both endpoints. A single high sample cannot establish
        # that the gate was under pressure during the preceding minute.
        if self.gate.refusal in refusals:
            self.refusal_intervals += 1
            self.refusals += refusals[self.gate.refusal]

    def report(self):
        idle = None
        if self.idle:
            # The same routes can recur in every snapshot. Even a sum of
            # independent tier peaks can exceed the real simultaneous peak.
            combined = [a + s for a, s in self.idle]
            idle = {
                "samples": len(combined),
                "anonymous_ge_6m_peak": max(a for a, _ in self.idle),
                "standard_ge_10m_peak": max(s for _, s in self.idle),
                "combined_p50": percentile(combined, 50),
                "combined_p95": percentile(combined, 95),
                "combined_peak": max(combined),
            }
        return {
            "samples": len(self.levels),
            "limit_changes": self.limit_changes,
            "zero_capacity_samples": self.zero_capacity,
            "p95_pct": round(percentile(self.levels, 95), 2) if self.levels else None,
            "peak_pct": round(max(self.levels), 2) if self.levels else None,
            "high_samples": self.high_samples,
            "high_seconds": round(self.high_seconds, 3) if self.levels else None,
            "longest_high_seconds": round(self.longest_seconds, 3) if self.levels else None,
            "gate_refusal_intervals_at_high": self.refusal_intervals,
            "gate_refusals_at_high": self.refusals if self.refusal_intervals else None,
            "local_idle_at_high": idle,
        }


@dataclass
class ActivationWaits:
    intervals: int = 0
    total: int = 0
    late: Counter = field(default_factory=Counter)
    observed: Counter = field(default_factory=Counter)

    def observe(self, kind, deltas):
        total = deltas.get(f"{kind}_activations_total")
        if total is None:
            return
        self.intervals += 1
        self.total += total
        previous = total
        for wait in WAITS:
            count = deltas.get(f"{kind}_activations_after_{wait}_total")
            if count is None:
                continue
            if count > previous:
                raise ValueError(f"inconsistent {kind} activation counts at {wait}")
            previous = count
            # A missing cutoff must not dilute its fraction with visits from
            # intervals where only the overall count was available.
            self.observed[wait] += total
            self.late[wait] += count

    def report(self):
        return {
            "intervals": self.intervals,
            "total": self.total if self.intervals else None,
            "at_least": {
                wait: {
                    "count": self.late[wait],
                    "observed": total,
                    "pct": round(100 * self.late[wait] / total, 2) if total else None,
                }
                for wait, total in self.observed.items()
            },
        }


@dataclass(frozen=True)
class Sample:
    time: datetime
    invocation: str | None
    fields: dict[str, int]

    def changes_since(self, old):
        return {
            key: value - old.fields[key]
            for key, value in self.fields.items()
            if key in old.fields and (key.endswith("_total") or key in PROCESS_COUNTERS)
        }


class NodeLoad:
    def __init__(self):
        self.start = None
        self.previous = None
        self.started = False
        self.samples = 0
        self.intervals = 0
        self.breaks = Counter()
        self.pressure = {name: Pressure(gate) for name, gate in GATES.items()}
        self.refusals = Counter()
        self.refusal_intervals = Counter()
        self.activations = {kind: ActivationWaits() for kind in ACTIVATIONS}

    def interval(self, sample):
        old = self.previous
        if old is None:
            return 0, {}
        seconds = (sample.time - old.time).total_seconds()
        if seconds <= 0:
            raise ValueError("expected strictly chronological summaries per node")
        if self.started or sample.invocation != old.invocation:
            self.breaks["restart"] += 1
            return 0, {}
        if seconds > MAX_INTERVAL_SECONDS:
            self.breaks["gap"] += 1
            return 0, {}
        # A restart marker can be lost in a filtered log. A rollback of any
        # monotone counter invalidates the whole pair, even for rising counters.
        deltas = sample.changes_since(old)
        if any(delta < 0 for delta in deltas.values()):
            self.breaks["counter_reset"] += 1
            return 0, {}
        self.intervals += 1
        return seconds, deltas

    def observe(self, sample, high_percent):
        seconds, deltas = self.interval(sample)
        refusals = {gate: deltas[f"{gate}_refusals_total"] for gate in REFUSALS
                    if f"{gate}_refusals_total" in deltas}
        self.refusals.update(refusals)
        self.refusal_intervals.update(refusals.keys())
        for kind, waits in self.activations.items():
            waits.observe(kind, deltas)

        for series in self.pressure.values():
            series.observe(sample.fields, high_percent, seconds, refusals)
        self.start = self.start or sample.time
        self.previous = sample
        self.started = False
        self.samples += 1

    def report(self):
        return {
            "from": self.start.isoformat(),
            "to": self.previous.time.isoformat(),
            "samples": self.samples,
            "intervals": self.intervals,
            "breaks": dict(self.breaks),
            "pressure": {name: series.report() for name, series in self.pressure.items()},
            "refusals": {
                key: {"count": self.refusals[key], "intervals": self.refusal_intervals[key]}
                for key in REFUSALS if self.refusal_intervals[key]
            },
            "activations": {kind: waits.report() for kind, waits in self.activations.items()},
        }


def read_event(line):
    if "node_load_summary" not in line and "node_started" not in line:
        return None
    record = json.loads(line)
    if not isinstance(record, dict):
        return None
    invocation = record.get("_SYSTEMD_INVOCATION_ID")
    if isinstance(record.get("MESSAGE"), str):
        record = json.loads(record["MESSAGE"])
    fields = record.get("fields") if isinstance(record, dict) else None
    if not isinstance(fields, dict) or fields.get("event") not in ("node_load_summary", "node_started"):
        return None
    node = record.get("node_id")
    if not isinstance(node, str) or not node:
        raise ValueError("missing node_id")
    if fields["event"] == "node_started":
        return node, None
    stamp = record.get("timestamp")
    if not isinstance(stamp, str):
        raise ValueError("missing timestamp")
    time = datetime.fromisoformat(stamp.replace("Z", "+00:00"))
    if time.tzinfo is None:
        raise ValueError("timestamp requires a UTC offset")
    numbers = {}
    for key, value in fields.items():
        if value is None or not (key in GAUGES or key.endswith("_total") or key in PROCESS_COUNTERS):
            continue
        if type(value) is not int or value < 0:
            raise ValueError(f"expected unsigned integer for {key}")
        numbers[key] = value
    if not numbers:
        raise ValueError("no supported load metrics")
    return node, Sample(time.astimezone(timezone.utc), invocation, numbers)


def analyze(lines, high_percent=DEFAULT_HIGH_PERCENT):
    nodes = {}
    for number, line in enumerate(lines, 1):
        try:
            event = read_event(line)
            if event is None:
                continue
            node, sample = event
            if node not in nodes:
                nodes[node] = NodeLoad()
            if sample is None:
                nodes[node].started = True
            else:
                nodes[node].observe(sample, high_percent)
        except ValueError as error:
            raise ValueError(f"line {number}: {error}") from error
    reports = {node: state.report() for node, state in nodes.items() if state.samples}
    if not reports:
        raise ValueError("no node_load_summary events found")
    return {"high_watermark_pct": high_percent, "max_interval_seconds": MAX_INTERVAL_SECONDS, "nodes": reports}


def print_report(report):
    print(f"High water >= {report['high_watermark_pct']}%   "
          f"Max sample gap {report['max_interval_seconds']}s   - = unavailable")
    for node, data in report["nodes"].items():
        print(f"\n{node}   {data['from']} to {data['to']}")
        breaks = "  ".join(f"{key}={count}" for key, count in data["breaks"].items())
        print(f"{data['samples']} samples   {data['intervals']} usable intervals   {breaks}".rstrip())
        print(f"{'Pool / tier':<20} {'high/n':>12} {'P95%':>8} {'peak%':>8} {'high s':>9} "
              f"{'longest s':>10} {'refused':>8} {'idle p50/max':>13}")
        for name, row in data["pressure"].items():
            if row["samples"]:
                idle = row["local_idle_at_high"]
                candidates = f"{idle['combined_p50']}/{idle['combined_peak']}" if idle else "-"
                denied = row["gate_refusals_at_high"]
                samples = f"{row['high_samples']}/{row['samples']}"
                print(f"{name:<20} {samples:>12} {row['p95_pct']:>8.2f} {row['peak_pct']:>8.2f} "
                      f"{row['high_seconds']:>9.1f} {row['longest_high_seconds']:>10.1f} "
                      f"{denied if denied is not None else '-':>8} {candidates:>13}")
            if row["zero_capacity_samples"]:
                print(f"{name} had zero capacity in {row['zero_capacity_samples']} samples")
        print("Refused = pool refusals between high samples, shared across tiers. "
              "Idle = local candidates at high samples only.")
        refusals = data["refusals"]
        counts = [f"{gate}={v['count']}" for gate, v in refusals.items() if v["count"]]
        print(f"Refusals ({len(refusals)}/{len(REFUSALS)} gates observed)  "
              + (", ".join(counts) or ("0" if refusals else "-")))
        partial = [gate for gate, v in refusals.items() if v["intervals"] != data["intervals"]]
        if partial:
            print("Partial refusal coverage  " + ", ".join(partial))
        for kind, waits in data["activations"].items():
            total = waits["total"]
            fractions = [
                f">={cutoff} {v['pct']}%" + (f" (n={v['observed']})" if v["observed"] != total else "")
                for cutoff, v in waits["at_least"].items() if v["observed"]
            ]
            print(f"{kind.capitalize()} activations  {total if total is not None else '-'}",
                  *fractions, sep="  ")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("log", nargs="?", default="-", help="JSONL file (default: stdin)")
    parser.add_argument("--high-watermark", type=int, default=DEFAULT_HIGH_PERCENT, metavar="PERCENT",
                        help=f"inclusive high utilization threshold (default: {DEFAULT_HIGH_PERCENT})")
    parser.add_argument("--json", action="store_true", help="include per-metric coverage and tier counts in JSON")
    args = parser.parse_args()
    if not 1 <= args.high_watermark <= 100:
        parser.error("--high-watermark must be between 1 and 100")
    try:
        if args.log == "-":
            report = analyze(sys.stdin, args.high_watermark)
        else:
            with open(args.log, encoding="utf-8-sig") as lines:
                report = analyze(lines, args.high_watermark)
    except (OSError, ValueError) as error:
        parser.error(str(error))
    if args.json:
        print(json.dumps(report, indent=2, allow_nan=False))
    else:
        print_report(report)


if __name__ == "__main__":
    main()
