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
CONNECTION_POOLS = ("sender", "receiver", "control")


def tier_limits(scope):
    return {name: f"{name}_limit" for name in (scope, f"{scope}_standard", f"{scope}_anonymous")}


def connection_fields():
    for role in CONNECTION_POOLS:
        yield f"{role}_connections"
        yield from tier_limits(role).values()
        yield from tier_limits(f"{role}_source").values()


# Keep the relay's field names so operators can compare a report with the
# original event. Source, HTTP and control limits do not measure idle pressure.
CAPACITY_FIELDS = (
    *connection_fields(),
    "resident_shares", *tier_limits("resident").values(),
    "resident_anonymous_source_limit", "resident_principal_limit",
    "public_senders", "public_receivers", "public_connection_limit", "public_sender_limit", "public_sender_threshold",
    "http_requests", "http_request_limit",
)


@dataclass(frozen=True)
class Pool:
    used: str
    limits: dict[str, str]
    gates: tuple[str, ...]
    configured_limits: tuple[str, ...] = ()

    def configuration(self, fields):
        return tuple(fields.get(key) for key in self.configured_limits or self.limits.values())


# An incoming tier competes with the entire pool, including owners. Public
# contribution has a separate, receiver-dependent ceiling.
PRESSURE_POOLS = {
    "sender": Pool("sender_connections", tier_limits("sender"), gates=("sender_global",)),
    "public_sender": Pool("public_senders", {"public_sender": "public_sender_threshold"},
                          gates=("public_sender",),
                          configured_limits=("public_connection_limit", "public_sender_limit")),
    # Actor attachment precedes registration and uses the same tier limits.
    # Transient actors can fill the table even when resident usage is lower.
    "resident": Pool("resident_shares", tier_limits("resident"), gates=("resident_global", "share_actor")),
}
# Only the deciding gate counts. The aggregate pool and admission counters
# overlap these, and must never contribute to a second refusal.
REFUSALS = tuple(gate for pool in PRESSURE_POOLS.values() for gate in pool.gates) + (
    "receiver_global", "public_receiver", "control_global",
    "sender_source", "receiver_source", "control_source",
    "resident_anonymous_source", "resident_principal",
    "http_request", "attempt_rate",
)
IDLE_ANONYMOUS = "idle_anonymous_ge_6m"
IDLE_STANDARD = "idle_standard_ge_10m"
PROCESS_COUNTERS = {"completed_sessions", "wire_bytes", "forwarded_bytes"}
GAUGES = {IDLE_ANONYMOUS, IDLE_STANDARD, *CAPACITY_FIELDS}


def percentile(values, percent):
    ordered = sorted(values)
    return ordered[math.ceil(len(ordered) * percent / 100) - 1]


def percentage(count, total):
    return round(100 * count / total, 2) if total else None


def local_idle(fields):
    anonymous, standard = fields.get(IDLE_ANONYMOUS), fields.get(IDLE_STANDARD)
    if anonymous is None or standard is None:
        return None
    return anonymous, standard


def idle_summary(samples):
    if not samples:
        return None
    # Routes recur across snapshots. Even adding independent tier peaks can
    # overstate the number that were idle at the same instant.
    combined = [a + s for a, s in samples]
    return {
        "samples": len(samples),
        "anonymous_ge_6m_peak": max(a for a, _ in samples),
        "standard_ge_10m_peak": max(s for _, s in samples),
        "combined_p50": percentile(combined, 50),
        "combined_p95": percentile(combined, 95),
        "combined_peak": max(combined),
    }


@dataclass
class Pressure:
    levels: list[float] = field(default_factory=list)
    zero_capacity: int = 0
    high_samples: int = 0
    high_seconds: float = 0
    longest_seconds: float = 0
    streak: float | None = None
    idle: list[tuple[int, int]] = field(default_factory=list)

    def observe(self, used, limit, high_percent, seconds, idle) -> bool:
        """Return whether this same watermark was high at both ends of a usable interval."""
        if used is None or not limit:
            # Receivers can leave no public capacity, even with zero senders.
            self.zero_capacity += limit == 0
            self.streak = None
            return False
        self.levels.append(100 * used / limit)
        if 100 * used < high_percent * limit:
            self.streak = None
            return False

        self.high_samples += 1
        if idle is not None:
            self.idle.append(idle)

        if self.streak is None or not seconds:
            self.streak = 0
            return False
        self.streak += seconds
        self.high_seconds += seconds
        self.longest_seconds = max(self.longest_seconds, self.streak)
        return True

    def report(self, limit_changes):
        return {
            "samples": len(self.levels),
            "limit_changes": limit_changes,
            "zero_capacity_samples": self.zero_capacity,
            "p95_pct": round(percentile(self.levels, 95), 2) if self.levels else None,
            "peak_pct": round(max(self.levels), 2) if self.levels else None,
            "high_samples": self.high_samples,
            "high_seconds": round(self.high_seconds, 3) if self.levels else None,
            "longest_high_seconds": round(self.longest_seconds, 3) if self.levels else None,
            "local_idle_at_high": idle_summary(self.idle),
        }


@dataclass
class HighRefusals:
    high_intervals: int = 0
    counter_intervals: int = 0
    refusals: int = 0
    refused_intervals: int = 0
    prior_idle: list[tuple[int, int]] = field(default_factory=list)

    def observe(self, delta, previous):
        self.high_intervals += 1
        if delta is None:
            return
        self.counter_intervals += 1
        if not delta:
            return
        self.refusals += delta
        self.refused_intervals += 1
        # A route first seen idle at the end may have become idle after the
        # refusal. Repeated attempts in one interval share one prior snapshot.
        idle = local_idle(previous.fields)
        if idle is not None:
            self.prior_idle.append(idle)

    def report(self, pool):
        observed = len(self.prior_idle)
        with_candidates = sum(a + s > 0 for a, s in self.prior_idle)
        return {
            "pool": pool,
            "high_intervals": self.high_intervals,
            "counter_intervals": self.counter_intervals,
            "counter_coverage_pct": percentage(self.counter_intervals, self.high_intervals),
            "refusals": self.refusals if self.counter_intervals else None,
            "refused_intervals": self.refused_intervals if self.counter_intervals else None,
            "intervals_with_idle_data": observed,
            "idle_coverage_pct": percentage(observed, self.refused_intervals),
            "intervals_with_candidates": with_candidates if observed else None,
            "with_candidates_pct": percentage(with_candidates, observed),
            "local_idle_before_refusal": idle_summary(self.prior_idle),
        }


class PoolLoad:
    def __init__(self, pool):
        self.pool = pool
        self.rows = {name: Pressure() for name in pool.limits}
        self.limit_changes = 0
        self.refusals = {gate: HighRefusals() for gate in pool.gates}

    def observe(self, sample, previous, high_percent, seconds, deltas):
        # A reserve change affects all gates in the pool even if the overall
        # ceiling is unchanged. Receiver traffic only moves the public threshold.
        if seconds:
            before = self.pool.configuration(previous.fields)
            after = self.pool.configuration(sample.fields)
            if before != after:
                seconds = 0
                if any(a != b and a is not None and b is not None for a, b in zip(before, after)):
                    self.limit_changes += 1

        # The relay records a deciding gate, never the rejected tier. Take
        # the union of qualifying intervals, not the union of high endpoints.
        used = sample.fields.get(self.pool.used)
        idle = local_idle(sample.fields)
        high = False
        for name, limit in self.pool.limits.items():
            if self.rows[name].observe(used, sample.fields.get(limit), high_percent, seconds, idle):
                high = True
        if high:
            for gate, counts in self.refusals.items():
                counts.observe(deltas.get(gate), previous)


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
                    "pct": percentage(self.late[wait], total),
                }
                for wait, total in self.observed.items()
            },
        }


@dataclass(frozen=True)
class Sample:
    time: datetime
    invocation: str | None
    fields: dict[str, int]

    def capacity(self):
        # Backfilling individual gauges could combine different policies or
        # resurrect a finite public limit that is no longer reported.
        return {"observed_at": self.time.isoformat(), **{key: self.fields.get(key) for key in CAPACITY_FIELDS}}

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
        self.awaiting_summary = False
        self.samples = 0
        self.intervals = 0
        self.breaks = Counter()
        self.pools = {name: PoolLoad(pool) for name, pool in PRESSURE_POOLS.items()}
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
        if self.awaiting_summary or sample.invocation != old.invocation:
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

        for pool in self.pools.values():
            pool.observe(sample, self.previous, high_percent, seconds, refusals)
        self.start = self.start or sample.time
        self.previous = sample
        self.awaiting_summary = False
        self.samples += 1

    def report(self):
        return {
            "from": self.start.isoformat(),
            "to": self.previous.time.isoformat(),
            "samples": self.samples,
            "intervals": self.intervals,
            "breaks": dict(self.breaks),
            "latest_capacity": None if self.awaiting_summary else self.previous.capacity(),
            "pressure": {name: row.report(pool.limit_changes) for pool in self.pools.values()
                         for name, row in pool.rows.items()},
            "refusals_at_high": {gate: counts.report(name) for name, pool in self.pools.items()
                                 for gate, counts in pool.refusals.items()},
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
                nodes[node].awaiting_summary = True
            else:
                nodes[node].observe(sample, high_percent)
        except ValueError as error:
            raise ValueError(f"line {number}: {error}") from error
    reports = {node: state.report() for node, state in nodes.items() if state.samples}
    if not reports:
        raise ValueError("no node_load_summary events found")
    return {"high_watermark_pct": high_percent, "max_interval_seconds": MAX_INTERVAL_SECONDS, "nodes": reports}


def idle_p50_max(idle):
    return f"{idle['combined_p50']}/{idle['combined_peak']}" if idle else "-"


def print_capacity(snapshot):
    if snapshot is None:
        print("Latest capacity unavailable after restart. No new summary yet.")
        return
    values = {key: str(value) if value is not None else "-" for key, value in snapshot.items()}

    def limits(scope):
        return "/".join(values[key] for key in tier_limits(scope).values())

    print(f"Latest capacity at {values['observed_at']}")
    print(f"{'Pool':<12} {'used':>7} {'global (owner/std/anon)':>26} {'per IP (owner/std/anon)':>26}")
    for role in CONNECTION_POOLS:
        print(f"{role:<12} {values[role + '_connections']:>7} {limits(role):>26} {limits(role + '_source'):>26}")
    print(f"{'resident':<12} {values['resident_shares']:>7} {limits('resident'):>26}")
    print(f"Resident limits   per principal={values['resident_principal_limit']}   "
          f"per anonymous source={values['resident_anonymous_source_limit']}")
    print(f"Public   senders={values['public_senders']}   receivers={values['public_receivers']}   "
          f"connection limit={values['public_connection_limit']}")
    print(f"         sender limit={values['public_sender_limit']}   sender threshold={values['public_sender_threshold']}")
    print(f"HTTP requests   used={values['http_requests']}   limit={values['http_request_limit']}")


def print_high_refusals(gates):
    if not any(row["high_intervals"] for row in gates.values()):
        print("No usable high intervals.")
        return
    print(f"{'High pool':<14} {'Refusal gate':<16} {'counter data':>12} {'refusals':>10} {'idle data':>12} "
          f"{'with idle %':>12} {'prior p50/max':>14}")
    for gate, row in gates.items():
        if not row["high_intervals"]:
            continue
        counters = f"{row['counter_intervals']}/{row['high_intervals']}"
        refusals = row["refusals"]
        refused = row["refused_intervals"]
        coverage = f"{row['intervals_with_idle_data']}/{refused}" if refused else "-"
        share = row["with_candidates_pct"]
        percent = f"{share:.2f}" if share is not None else "-"
        print(f"{row['pool']:<14} {gate:<16} {counters:>12} {refusals if refusals is not None else '-':>10} "
              f"{coverage:>12} {percent:>12} {idle_p50_max(row['local_idle_before_refusal']):>14}")
    print("Counter data covers high intervals once per gate. Idle data covers intervals with refusals.")
    print("With idle % uses only intervals with both local counts at the start.")
    if gates["share_actor"]["refusals"]:
        print("share_actor checks capacity before role selection. Transient actors also occupy slots.")


def print_report(report):
    print(f"High water >= {report['high_watermark_pct']}%   "
          f"Max sample gap {report['max_interval_seconds']}s   - = unavailable")
    for node, data in report["nodes"].items():
        print(f"\n{node}   {data['from']} to {data['to']}")
        breaks = "  ".join(f"{key}={count}" for key, count in data["breaks"].items())
        print(f"{data['samples']} samples   {data['intervals']} usable intervals   {breaks}".rstrip())
        print_capacity(data["latest_capacity"])
        print()
        print(f"{'Pool / tier':<20} {'high/n':>12} {'P95%':>8} {'peak%':>8} {'high s':>9} "
              f"{'longest s':>10} {'idle p50/max':>13}")
        for name, row in data["pressure"].items():
            if row["samples"]:
                samples = f"{row['high_samples']}/{row['samples']}"
                print(f"{name:<20} {samples:>12} {row['p95_pct']:>8.2f} {row['peak_pct']:>8.2f} "
                      f"{row['high_seconds']:>9.1f} {row['longest_high_seconds']:>10.1f} "
                      f"{idle_p50_max(row['local_idle_at_high']):>13}")
            if row["zero_capacity_samples"]:
                print(f"{name} had zero capacity in {row['zero_capacity_samples']} samples")
        print_high_refusals(data["refusals_at_high"])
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
