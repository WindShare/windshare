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


class CapacityTests(unittest.TestCase):
    def test_idle_nodes_with_identical_pressure_keep_their_effective_limits(self):
        def idle(node, limit):
            return event(0, node=node, public_senders=0, public_receivers=0,
                         public_connection_limit=limit, public_sender_limit=limit * 3 // 4,
                         public_sender_threshold=limit * 3 // 4)

        nodes = LOAD.analyze([idle("small", 64), idle("large", 4096)])["nodes"]
        self.assertEqual(nodes["small"]["pressure"], nodes["large"]["pressure"])
        for node, limit in (("small", 64), ("large", 4096)):
            capacity = nodes[node]["latest_capacity"]
            self.assertEqual(capacity["public_connection_limit"], limit)
            self.assertEqual(capacity["public_senders"], 0)

    def test_latest_summary_preserves_distinct_scopes_and_dynamic_threshold(self):
        fields = dict(
            sender_connections=37, sender_limit=512, sender_standard_limit=448,
            sender_anonymous_limit=384, sender_source_limit=17,
            sender_source_standard_limit=15, sender_source_anonymous_limit=13,
            receiver_connections=60, receiver_limit=256, receiver_standard_limit=224,
            receiver_anonymous_limit=192, receiver_source_limit=24,
            receiver_source_standard_limit=21, receiver_source_anonymous_limit=18,
            control_connections=2, control_limit=32, control_standard_limit=28,
            control_anonymous_limit=24, control_source_limit=8,
            control_source_standard_limit=7, control_source_anonymous_limit=6,
            resident_shares=51, resident_limit=100, resident_standard_limit=90,
            resident_anonymous_limit=80, resident_principal_limit=30,
            resident_anonymous_source_limit=5, http_requests=1, http_request_limit=64,
            public_senders=34, public_receivers=60, public_connection_limit=100,
            public_sender_limit=75, public_sender_threshold=40,
        )
        data = report(event(0, public_sender_threshold=75, sender_limit=256),
                      event(60, **fields, sender_global_refusals_total=7, idle_standard_ge_10m=5))
        self.assertEqual(data["latest_capacity"], {"observed_at": "2026-01-01T00:01:00+00:00", **fields})

    def test_no_backfill_after_partial_sample_or_restart(self):
        old = event(0, public_sender_threshold=48, sender_limit=512, receiver_source_limit=24)
        partial = event(60, public_sender_threshold=0, sender_limit=None, receiver_connections=0)
        started = event(61, event="node_started")
        capacity = report(old, partial)["latest_capacity"]
        self.assertIsNone(capacity["sender_limit"])
        self.assertIsNone(capacity["receiver_source_limit"])
        self.assertEqual(capacity["public_sender_threshold"], 0)
        self.assertEqual(capacity["receiver_connections"], 0)
        self.assertIsNone(report(old, partial, started)["latest_capacity"])
        fresh = report(old, partial, started, event(120, resident_shares=2))["latest_capacity"]
        self.assertEqual(fresh["resident_shares"], 2)
        self.assertIsNone(fresh["public_sender_threshold"])

    def test_snapshot_only_gauges_are_validated_but_do_not_break_pressure_intervals(self):
        def sample(time, source):
            return event(time, sender_connections=90, sender_limit=100, sender_source_limit=source)

        data = report(sample(0, 17), sample(60, 10))
        self.assertEqual(data["pressure"]["sender"]["high_seconds"], 60)
        self.assertEqual(data["latest_capacity"]["sender_source_limit"], 10)
        for invalid in (-1, True, 1.5, "17"):
            with self.subTest(invalid=invalid), self.assertRaisesRegex(ValueError, "sender_source_limit"):
                report(sample(0, invalid))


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
        high = data["refusals_at_high"]["public_sender"]
        self.assertEqual(high["high_intervals"], 2)
        self.assertEqual(high["refusals"], 2)
        self.assertEqual(high["refused_intervals"], 1)
        self.assertEqual(high["local_idle_before_refusal"]["combined_peak"], 10)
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
        self.assertEqual(data["refusals_at_high"]["resident_global"]["refusals"], 3)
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


class HighRefusalTests(unittest.TestCase):
    def test_actor_refusals_can_precede_registration_at_full_resident_capacity(self):
        def sample(time, actors, anonymous, standard):
            return event(time, resident_shares=100, resident_limit=100, resident_standard_limit=90,
                         resident_anonymous_limit=80, share_actor_refusals_total=actors,
                         resident_global_refusals_total=0, idle_anonymous_ge_6m=anonymous,
                         idle_standard_ge_10m=standard)

        data = report(sample(0, 10, 4, 6), sample(60, 15, 0, 0))
        self.assertEqual(data["pressure"]["resident"]["high_seconds"], 60)
        self.assertEqual(data["refusals"]["share_actor"], {"count": 5, "intervals": 1})
        high = data["refusals_at_high"]
        actor = high["share_actor"]
        self.assertEqual(actor["pool"], "resident")
        self.assertEqual(actor["high_intervals"], 1)
        self.assertEqual(actor["refusals"], 5)
        self.assertEqual(actor["refused_intervals"], 1)
        self.assertEqual(actor["with_candidates_pct"], 100)
        self.assertEqual(actor["local_idle_before_refusal"]["combined_peak"], 10)
        self.assertEqual(high["resident_global"]["refusals"], 0)
        self.assertIsNone(high["resident_global"]["local_idle_before_refusal"])

    def test_actor_refusals_outside_resident_pressure_only_count_towards_totals(self):
        def sample(time, used, actors):
            return event(time, resident_shares=used, resident_limit=100,
                         sender_connections=100, sender_limit=100, share_actor_refusals_total=actors)

        data = report(sample(0, 70, 0), sample(60, 90, 5), sample(120, 90, 5))
        self.assertEqual(data["refusals"]["share_actor"]["count"], 5)
        high = data["refusals_at_high"]
        self.assertEqual(high["share_actor"]["high_intervals"], 1)
        self.assertEqual(high["share_actor"]["refusals"], 0)
        self.assertIsNone(high["resident_global"]["refusals"])

    def test_shared_watermarks_keep_counter_coverage_and_prior_idle_separate(self):
        def sample(time, actors, residents, idle):
            return event(time, resident_shares=70, resident_limit=100, resident_anonymous_limit=80,
                         share_actor_refusals_total=actors, resident_global_refusals_total=residents,
                         idle_anonymous_ge_6m=idle, idle_standard_ge_10m=0)

        high = report(sample(0, None, 0, 0), sample(60, 5, 1, 3),
                      sample(120, 7, 2, 9))["refusals_at_high"]
        actor, resident = high["share_actor"], high["resident_global"]
        self.assertEqual(actor["counter_coverage_pct"], 50)
        self.assertEqual(resident["counter_coverage_pct"], 100)
        self.assertEqual(actor["refusals"], 2)
        self.assertEqual(resident["refusals"], 2)
        self.assertEqual(actor["with_candidates_pct"], 100)
        self.assertEqual(resident["with_candidates_pct"], 50)

    def test_later_idle_peak_does_not_explain_prior_refusals_or_multiply_them_by_tier(self):
        def sample(time, used, idle, refused):
            return event(time, sender_connections=used, sender_limit=400,
                         sender_standard_limit=350, sender_anonymous_limit=300,
                         sender_global_refusals_total=refused, idle_anonymous_ge_6m=idle,
                         idle_standard_ge_10m=0, idle_owner_ge_10m=20)

        data = report(sample(0, 400, 0, 0), sample(60, 400, 0, 3),
                      sample(120, 100, 0, 3), sample(180, 400, 80, 3))
        self.assertEqual(data["pressure"]["sender"]["local_idle_at_high"]["combined_peak"], 80)
        high = data["refusals_at_high"]["sender_global"]
        self.assertEqual(high["high_intervals"], 1)
        self.assertEqual(high["refusals"], 3)
        self.assertEqual(high["refused_intervals"], 1)
        self.assertEqual(high["idle_coverage_pct"], 100)
        self.assertEqual(high["with_candidates_pct"], 0)
        self.assertEqual(high["local_idle_before_refusal"]["combined_peak"], 0)

    def test_partial_counters_and_idle_use_separate_interval_denominators(self):
        def sample(time, count, anonymous, standard):
            return event(time, sender_connections=70, sender_limit=100, sender_anonymous_limit=75,
                         sender_global_refusals_total=count, idle_anonymous_ge_6m=anonymous,
                         idle_standard_ge_10m=standard)

        high = report(
            sample(0, 0, 0, 0), sample(60, 7, 4, 2), sample(120, 8, None, 9),
            sample(180, 9, 40, 2), sample(240, 9, 30, 9), sample(300, None, 1, 1),
        )["refusals_at_high"]["sender_global"]
        self.assertEqual(high["high_intervals"], 5)
        self.assertEqual(high["counter_intervals"], 4)
        self.assertEqual(high["counter_coverage_pct"], 80)
        self.assertEqual(high["refusals"], 9)
        self.assertEqual(high["refused_intervals"], 3)
        self.assertEqual(high["intervals_with_idle_data"], 2)
        self.assertEqual(high["idle_coverage_pct"], 66.67)
        self.assertEqual(high["intervals_with_candidates"], 1)
        self.assertEqual(high["with_candidates_pct"], 50)
        self.assertEqual(high["local_idle_before_refusal"], {
            "samples": 2, "anonymous_ge_6m_peak": 4, "standard_ge_10m_peak": 2,
            "combined_p50": 0, "combined_p95": 6, "combined_peak": 6,
        })

    def test_absent_counters_no_refusals_and_missing_prior_idle_are_distinct(self):
        def sample(time, count):
            return event(time, resident_shares=90, resident_limit=100,
                         resident_global_refusals_total=count, resident_principal_refusals_total=time,
                         idle_anonymous_ge_6m=3, idle_standard_ge_10m=2 if time else None)

        for count, coverage in ((None, None), (0, None), (1, 0)):
            with self.subTest(count=count):
                high = report(sample(0, 0), sample(60, count))["refusals_at_high"]["resident_global"]
                self.assertEqual(high["refusals"], count)
                self.assertEqual(high["counter_coverage_pct"], 0 if count is None else 100)
                self.assertEqual(high["idle_coverage_pct"], coverage)
                self.assertIsNone(high["with_candidates_pct"])
                self.assertIsNone(high["local_idle_before_refusal"])

    def test_reserve_reload_splits_shared_gate_even_when_total_limit_stays_high(self):
        def sample(time, standard, count, idle):
            return event(time, resident_shares=98, resident_limit=100, resident_standard_limit=standard,
                         resident_global_refusals_total=count, share_actor_refusals_total=2 * count,
                         idle_anonymous_ge_6m=idle, idle_standard_ge_10m=0)

        data = report(sample(0, 90, 0, 10), sample(60, 80, 7, 2), sample(120, 80, 8, 0))
        for gate, delta in (("resident_global", 1), ("share_actor", 2)):
            with self.subTest(gate=gate):
                self.assertEqual(data["refusals"][gate]["count"], 8 * delta)
                high = data["refusals_at_high"][gate]
                self.assertEqual(high["high_intervals"], 1)
                self.assertEqual(high["refusals"], delta)
                self.assertEqual(high["local_idle_before_refusal"]["combined_peak"], 2)

    def test_each_gate_requires_its_own_high_interval_and_refusal_delta(self):
        def sample(time, senders, n):
            return event(time, sender_connections=senders, sender_limit=100,
                         sender_global_refusals_total=3 * n, sender_source_refusals_total=5 * n,
                         public_senders=40, public_sender_threshold=40, public_sender_limit=45,
                         public_connection_limit=60, public_sender_refusals_total=2 * n,
                         resident_shares=90, resident_limit=100, resident_global_refusals_total=0,
                         resident_principal_refusals_total=n, idle_anonymous_ge_6m=4, idle_standard_ge_10m=3)

        data = report(sample(0, 84, 0), sample(60, 85, 1))
        high = data["refusals_at_high"]
        self.assertEqual(data["refusals"]["sender_global"]["count"], 3)
        self.assertEqual(high["sender_global"]["high_intervals"], 0)
        self.assertIsNone(high["sender_global"]["refusals"])
        self.assertEqual(high["public_sender"]["refusals"], 2)
        self.assertEqual(high["public_sender"]["with_candidates_pct"], 100)
        self.assertEqual(high["resident_global"]["refusals"], 0)
        self.assertIsNone(high["resident_global"]["with_candidates_pct"])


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
        high = data["refusals_at_high"]["sender_global"]
        self.assertEqual(high["high_intervals"], 4)
        self.assertEqual(high["refusals"], 10)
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
