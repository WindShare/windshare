import importlib.util
import json
from datetime import datetime, timedelta, timezone
from pathlib import Path
import unittest


SCRIPT = Path(__file__).with_name("analyze-relay-load.py")
SPEC = importlib.util.spec_from_file_location("analyze_relay_load", SCRIPT)
LOAD = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(LOAD)


def event(seconds, node="a", event="node_load_summary", **fields):
    stamp = datetime(2026, 1, 1, tzinfo=timezone.utc) + timedelta(seconds=seconds)
    return json.dumps({
        "node_id": node,
        "timestamp": stamp.isoformat().replace("+00:00", "Z"),
        "fields": {"event": event, **fields},
    })


def report(*lines, high=85):
    return LOAD.analyze(lines, high)["nodes"]["a"]


class PressureTests(unittest.TestCase):
    def test_dynamic_public_capacity_and_simultaneous_candidates(self):
        def sample(time, threshold, anonymous, standard, refused):
            return event(time, public_senders=34, public_sender_threshold=threshold,
                         public_sender_limit=75, public_connection_limit=100,
                         public_sender_refusals_total=refused,
                         idle_anonymous_ge_6m=anonymous, idle_standard_ge_10m=standard,
                         idle_owner_ge_10m=100, idle_anonymous_ge_10m=anonymous)

        data = report(
            sample(0, 75, 30, 0, 10),
            sample(60, 40, 8, 2, 14),
            sample(121.5, 35, 1, 7, 16),
            sample(181.5, 40, 1, 7, 16),
            sample(242, 75, 20, 5, 17),
        )
        row = data["pressure"]["public_sender"]
        self.assertEqual(row["high_samples"], 3)
        self.assertEqual(row["limit_changes"], 0)
        self.assertEqual(row["peak_pct"], 97.14)
        self.assertEqual(row["longest_high_seconds"], 121.5)
        self.assertEqual(row["gate_refusals_at_high"], 2)
        self.assertEqual(data["refusals"]["public_sender"]["count"], 7)
        self.assertEqual(row["local_idle_at_high"], {
            "samples": 3, "anonymous_ge_6m_peak": 8, "standard_ge_10m_peak": 7,
            "combined_p50": 8, "combined_p95": 10, "combined_peak": 10,
        })

    def test_tier_reserves_use_the_entire_pool_and_reload_preserves_deltas(self):
        def sample(time, limit, denied):
            return event(time, sender_connections=75, sender_limit=100,
                         sender_standard_limit=87, sender_anonymous_limit=75,
                         resident_shares=91, resident_public=30, resident_limit=limit,
                         resident_standard_limit=limit - 10, resident_anonymous_limit=limit - 20,
                         resident_global_refusals_total=denied)

        data = report(sample(0, 100, 2), sample(60, 80, 4), sample(121, 80, 7))
        rows = data["pressure"]
        self.assertEqual(rows["resident"]["longest_high_seconds"], 61)
        self.assertEqual(rows["resident"]["limit_changes"], 1)
        self.assertEqual(rows["resident"]["peak_pct"], 113.75)
        self.assertEqual(rows["resident"]["gate_refusals_at_high"], 3)
        self.assertEqual(data["refusals"]["resident_global"]["count"], 5)
        self.assertEqual(rows["resident_standard"]["peak_pct"], 130)
        self.assertEqual(rows["sender"]["high_samples"], 0)
        self.assertEqual(rows["sender_standard"]["high_seconds"], 121)
        self.assertEqual(rows["sender_anonymous"]["peak_pct"], 100)
        self.assertIsNone(rows["sender_anonymous"]["local_idle_at_high"])

    def test_missing_and_zero_capacity_do_not_imply_an_empty_or_full_pool(self):
        high = dict(public_sender_threshold=8, public_senders=8, idle_anonymous_ge_6m=5)
        row = report(
            event(0, **high), event(60, public_sender_threshold=0, public_senders=0),
            event(120, **high), event(180, resident_shares=6), event(240, **high),
        )["pressure"]["public_sender"]
        self.assertEqual(row["samples"], 3)
        self.assertEqual(row["zero_capacity_samples"], 1)
        self.assertEqual(row["high_seconds"], 0)
        self.assertIsNone(row["local_idle_at_high"])

    def test_nearest_rank_and_short_spike(self):
        samples = [event(i * 60, sender_connections=i, sender_limit=20) for i in range(1, 21)]
        row = report(*samples, high=100)["pressure"]["sender"]
        self.assertEqual(row["p95_pct"], 95)
        self.assertEqual(row["peak_pct"], 100)
        self.assertEqual(row["high_samples"], 1)
        self.assertEqual(row["high_seconds"], 0)


class CounterTests(unittest.TestCase):
    def test_high_runs_and_counters_do_not_cross_restarts_gaps_or_resets(self):
        def sample(time, count, sessions):
            return event(time, sender_connections=90, sender_limit=100,
                         completed_sessions=sessions, sender_global_refusals_total=count)

        data = report(
            sample(0, 10, 0), sample(60, 11, 2),
            event(65, event="node_started"), sample(125, 20, 5), sample(186, 22, 7),
            sample(246, 25, 0), sample(306, 28, 1),
            sample(426, 99, 2), sample(486, 103, 3),
        )
        self.assertEqual(data["breaks"], {"restart": 1, "gap": 1, "counter_reset": 1})
        self.assertEqual(data["refusals"]["sender_global"], {"count": 10, "intervals": 4})
        self.assertEqual(data["pressure"]["sender"]["high_seconds"], 241)
        self.assertEqual(data["pressure"]["sender"]["longest_high_seconds"], 61)

    def test_journal_invocations_and_interleaved_nodes(self):
        def journal(time, invocation, count):
            return json.dumps({"_SYSTEMD_INVOCATION_ID": invocation,
                               "MESSAGE": event(time, sender_source_refusals_total=count)})

        data = LOAD.analyze([
            journal(0, "one", 3), event(0, node="b", sender_source_refusals_total=40),
            journal(61, "two", 8), event(60, node="b", sender_source_refusals_total=47),
            journal(122, "two", 10),
        ])["nodes"]
        self.assertEqual(data["a"]["refusals"]["sender_source"]["count"], 2)
        self.assertEqual(data["a"]["breaks"], {"restart": 1})
        self.assertEqual(data["b"]["refusals"]["sender_source"]["count"], 7)

    def test_deciding_gates_only_and_missing_samples_are_not_zeros(self):
        def sample(time, n, **fields):
            return event(time, sender_connections=10, sender_limit=100,
                         sender_source_refusals_total=n, sender_global_refusals_total=0,
                         sender_refusals_total=n, admission_refusals_total=4 * n,
                         public_sender_refusals_total=n, public_receiver_refusals_total=n,
                         public_connection_refusals_total=2 * n,
                         http_request_refusals_total=2 * n, attempt_rate_refusals_total=3 * n, **fields)

        data = report(sample(0, 5, resident_principal_refusals_total=23), sample(60, 7),
                      sample(120, 8, resident_principal_refusals_total=27))
        self.assertEqual({k: v["count"] for k, v in data["refusals"].items()}, {
            "sender_source": 3, "sender_global": 0, "public_sender": 3, "public_receiver": 3,
            "http_request": 6, "attempt_rate": 9,
        })
        self.assertEqual(data["pressure"]["sender"]["high_samples"], 0)
        self.assertIsNone(data["pressure"]["public_sender"]["p95_pct"])

    def test_first_and_repeat_waits_use_overlapping_cutoffs_with_paired_denominators(self):
        data = report(
            event(0, first_activations_total=50, first_activations_after_6m_total=2,
                  first_activations_after_10m_total=1, repeat_activations_total=9,
                  repeat_activations_after_6m_total=1),
            event(60, first_activations_total=55, first_activations_after_6m_total=5,
                  first_activations_after_10m_total=2, repeat_activations_total=11,
                  repeat_activations_after_6m_total=2),
            event(120, first_activations_total=65, repeat_activations_total=11),
        )["activations"]
        self.assertEqual(data["first"]["total"], 15)
        self.assertEqual(data["first"]["at_least"]["6m"], {"observed": 5, "count": 3, "pct": 60})
        self.assertEqual(data["first"]["at_least"]["10m"]["pct"], 20)
        self.assertEqual(data["repeat"]["at_least"]["6m"]["pct"], 50)
        self.assertNotIn("1h", data["first"]["at_least"])

    def test_no_visits_has_no_late_fraction(self):
        data = report(*(event(t, first_activations_total=15, first_activations_after_6m_total=3)
                        for t in (0, 60)))
        self.assertIsNone(data["activations"]["first"]["at_least"]["6m"]["pct"])
        self.assertIsNone(data["activations"]["repeat"]["total"])

    def test_reject_invalid_or_out_of_order_summaries(self):
        lines = [event(0, resident_shares=0), event(60, resident_shares=1)]
        with self.assertRaisesRegex(ValueError, "chronological"):
            report(*reversed(lines))
        with self.assertRaisesRegex(ValueError, "line 2"):
            report(lines[0], '{"fields":{"event":"node_load_summary"')
        with self.assertRaisesRegex(ValueError, "no node_load_summary"):
            report("unrelated notice", event(0, event="node_started"))
        with self.assertRaisesRegex(ValueError, "sender_limit"):
            report(event(0, sender_limit=True))
        with self.assertRaisesRegex(ValueError, "inconsistent first"):
            report(event(0, first_activations_total=0, first_activations_after_6m_total=0),
                   event(60, first_activations_total=1, first_activations_after_6m_total=2))
