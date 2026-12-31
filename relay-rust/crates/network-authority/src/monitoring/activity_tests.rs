use super::*;
use crate::monitoring::Service;
use crate::{LoadInterval, RelaySample};

#[test]
fn completed_requests_are_separated_by_service_and_outcome() {
    let mut activity = Activity::new(90);
    activity.record(100, Outcome::Response(Operation::Register, 428));
    activity.record(100, Outcome::AccountCreated);
    activity.record(100, Outcome::Response(Operation::Register, 200));
    activity.record(100, Outcome::Response(Operation::Login, 403));
    activity.record(100, Outcome::Response(Operation::Login, 429));
    activity.record(100, Outcome::Response(Operation::SetPassword, 503));
    activity.record(101, Outcome::HandlerError(Operation::RefreshTicket));
    activity.record(101, Outcome::Response(Operation::ApproveDevice, 400));
    activity.record(102, Outcome::Response(Operation::ReportUsage, 200));
    let report = activity.report(102);
    assert_eq!(report.covered_seconds, 12);
    assert_eq!(report.accounts_created, 1);
    assert_eq!(
        report.total,
        Counts {
            requests: 9,
            server_errors: 2,
            rate_limited: 1,
            challenges: 1,
            other_4xx: 2,
        }
    );
    for row in &report.services {
        let counts = row.counts;
        match row.service {
            Service::Registration => assert_eq!((counts.requests, counts.challenges), (3, 1)),
            Service::Login => assert_eq!((counts.rate_limited, counts.other_4xx), (1, 1)),
            Service::Accounts | Service::Tickets => assert_eq!(counts.server_errors, 1),
            Service::Devices => assert_eq!(counts.other_4xx, 1),
            Service::Nodes => assert_eq!(counts.requests, 1),
        }
    }
}

#[test]
fn only_later_successes_for_the_same_operation_survive_a_moving_minute_boundary() {
    let mut activity = Activity::new(1_000);
    activity.record(1_000, Outcome::HandlerError(Operation::Login));
    activity.record(1_001, Outcome::Response(Operation::Login, 200));
    activity.record(1_002, Outcome::Response(Operation::Login, 503));
    activity.record(1_002, Outcome::Response(Operation::Login, 200));
    activity.record(1_003, Outcome::AccountCreated);
    activity.record(1_003, Outcome::HandlerError(Operation::ReportUsage));
    for status in [103, 302, 429, 428, 401, 200, 204] {
        activity.record(1_004, Outcome::Response(Operation::Login, status));
    }

    for now in [1_004, 1_062, 1_064, 1_901] {
        let report = activity.report(now);
        let errors: Vec<_> = report
            .last_errors
            .iter()
            .map(|e| (e.service, e.at, e.subsequent_successes))
            .collect();
        assert_eq!(
            errors,
            [(Service::Login, 1_002, 2), (Service::Nodes, 1_003, 0)]
        );
    }
    let report = activity.report(1_902);
    assert_eq!(report.last_errors.len(), 1);
    assert_eq!(report.last_errors[0].service, Service::Nodes);
    assert!(activity.report(1_903).last_errors.is_empty());
}

#[test]
fn account_creation_cannot_confirm_registration_email_delivery() {
    let mut activity = Activity::new(0);
    activity.record(1, Outcome::Response(Operation::SendRegistrationEmail, 503));
    activity.record(2, Outcome::HandlerError(Operation::Register));
    activity.record(3, Outcome::AccountCreated);
    activity.record(4, Outcome::AccountCreated);

    let report = activity.report(62);
    assert_eq!(report.accounts_created, 2);
    let registration = &report.services[Service::Registration as usize].counts;
    assert_eq!((registration.requests, registration.server_errors), (4, 2));
    let errors = serde_json::to_value(report.last_errors).unwrap();
    assert_eq!(
        errors,
        serde_json::json!([
            {"service":"registration", "operation":"registration_send_email", "at":1, "subsequent_successes":0},
            {"service":"registration", "operation":"account_register", "at":2, "subsequent_successes":2}
        ])
    );
    activity.record(63, Outcome::Response(Operation::SendRegistrationEmail, 200));
    activity.record(64, Outcome::Response(Operation::SendRegistrationEmail, 200));
    assert!(
        activity
            .report(64)
            .last_errors
            .iter()
            .all(|e| e.subsequent_successes == 2)
    );
    activity.record(65, Outcome::HandlerError(Operation::Register));
    let errors = activity.report(901).last_errors;
    assert_eq!(errors.len(), 1);
    assert_eq!(
        (
            errors[0].operation,
            errors[0].at,
            errors[0].subsequent_successes
        ),
        ("account_register", 65, 0)
    );
}

#[test]
fn relay_receipts_and_sync_responses_have_independent_recovery_evidence() {
    let mut activity = Activity::new(1_000);
    for op in [
        Operation::ReportUsage,
        Operation::SyncBlocks,
        Operation::SyncRevocations,
    ] {
        activity.record(1_000, Outcome::HandlerError(op));
    }
    observe(&mut activity, relay(1, 1_001, 1, 1, None));
    activity.record(1_002, Outcome::Response(Operation::ReportUsage, 200));
    activity.record(1_003, Outcome::Response(Operation::SyncBlocks, 200));
    let report = activity.report(1_060);
    let nodes = &report.services[Service::Nodes as usize].counts;
    assert_eq!((nodes.requests, nodes.server_errors), (6, 3));
    let successes: std::collections::BTreeMap<_, _> = report
        .last_errors
        .iter()
        .map(|error| (error.operation, error.subsequent_successes))
        .collect();
    assert_eq!(
        successes,
        std::collections::BTreeMap::from([
            ("node_report_usage", 2),
            ("node_sync_blocks", 1),
            ("node_sync_revocations", 0)
        ])
    );
    activity.record(1_900, Outcome::Response(Operation::SyncRevocations, 200));
    assert!(activity.report(1_900).last_errors.is_empty());
}

#[test]
fn rolling_window_expires_idle_slots_and_resets_on_reuse_and_restart() {
    let mut activity = Activity::new(1_000);
    let window = WINDOW_SECONDS as u64;
    activity.record(1_000, Outcome::AccountCreated);
    activity.record(1_001, Outcome::Response(Operation::RefreshTicket, 500));
    let last = 1_000 + window;
    assert_eq!(activity.report(last - 1).total.requests, 2);
    let report = activity.report(last);
    assert_eq!(report.covered_seconds, window);
    assert_eq!(report.total.requests, 1);
    assert_eq!(report.accounts_created, 0);
    activity.record(last, Outcome::Response(Operation::Login, 429));
    let report = activity.report(last + 1);
    assert_eq!(report.total.requests, 1);
    assert_eq!(report.total.server_errors, 0);
    assert_eq!(report.accounts_created, 0);
    assert_eq!(activity.report(last + 10 * window).total, Counts::default());

    let restarted = Activity::new(last).report(last);
    assert_eq!(restarted.covered_seconds, 0);
    assert_eq!(restarted.total, Counts::default());
    assert!(
        restarted.minutes[..WINDOW_MINUTES - 1]
            .iter()
            .all(Option::is_none)
    );
    assert_eq!(
        restarted.minutes[WINDOW_MINUTES - 1],
        Some(Minute {
            first_second: last,
            last_second: last,
            ..Minute::default()
        })
    );
}

#[test]
fn startup_second_and_idle_time_are_distinct_from_missing_history() {
    let mut activity = Activity::new(10);
    activity.record(10, Outcome::AccountCreated);
    let startup = activity.report(10);
    assert_eq!(startup.covered_seconds, 0);
    let initial = startup.minutes[WINDOW_MINUTES - 1].as_ref().unwrap();
    assert_eq!(initial.total.requests, 1);

    let report = activity.report(130);
    let observed: Vec<_> = report.minutes.into_iter().flatten().collect();
    assert_eq!(
        observed,
        [
            Minute {
                first_second: 10,
                last_second: 10,
                total: startup.total,
                services: vec![ServiceReport {
                    service: Service::Registration,
                    counts: startup.total,
                }],
                accounts_created: 1,
                ..Minute::default()
            },
            Minute {
                first_second: 11,
                last_second: 70,
                ..Minute::default()
            },
            Minute {
                first_second: 71,
                last_second: 130,
                ..Minute::default()
            },
        ]
    );
}

#[test]
fn rolling_minutes_partition_the_same_seconds_as_the_summary() {
    let mut activity = Activity::new(1_000);
    let now = 2_033;
    activity.record(now - 900, Outcome::AccountCreated);
    activity.record(now - 899, Outcome::HandlerError(Operation::RefreshTicket));
    activity.record(now - 60, Outcome::AccountCreated);
    activity.record(now - 59, Outcome::Response(Operation::Login, 429));
    activity.record(now, Outcome::Response(Operation::SetPassword, 500));
    activity.record(now, Outcome::Response(Operation::ApproveDevice, 428));
    let report = activity.report(now);
    let minutes = report.minutes.map(Option::unwrap);
    assert_eq!(minutes[0].first_second, now - 899);
    assert_eq!(minutes[0].total.server_errors, 1);
    assert_eq!(minutes[WINDOW_MINUTES - 2].accounts_created, 1);
    assert_eq!(
        minutes[WINDOW_MINUTES - 1].total,
        Counts {
            requests: 3,
            server_errors: 1,
            rate_limited: 1,
            challenges: 1,
            other_4xx: 0,
        }
    );
    assert_eq!(minutes[WINDOW_MINUTES - 1].first_second, now - 59);
    assert_eq!(minutes[WINDOW_MINUTES - 1].last_second, now);
    let mut total = Counts::default();
    for minute in &minutes {
        total.add(minute.total);
    }
    assert_eq!(total, report.total);
    assert_eq!(
        minutes.iter().map(|m| m.accounts_created).sum::<u32>(),
        report.accounts_created
    );
    assert_eq!(report.total.requests, 5);
    assert_eq!(report.accounts_created, 1);
}

#[test]
fn identical_window_and_minute_totals_preserve_different_error_origins() {
    let sample = |first, second| {
        let mut activity = Activity::new(1_001);
        activity.record(1_001, Outcome::HandlerError(first));
        activity.record(1_060, Outcome::Response(first, 403));
        activity.record(1_061, Outcome::Response(second, 503));
        activity.record(1_120, Outcome::Response(second, 403));
        activity.report(1_180)
    };
    let a = sample(Operation::Login, Operation::ReportUsage);
    let b = sample(Operation::ReportUsage, Operation::Login);
    assert_eq!(a.services, b.services);
    let observed = |report: Report| {
        report
            .minutes
            .into_iter()
            .flatten()
            .map(|m| (m.total, m.services))
            .collect::<Vec<_>>()
    };
    let counts = Counts {
        requests: 2,
        server_errors: 1,
        other_4xx: 1,
        ..Counts::default()
    };
    let active = |service| (counts, vec![ServiceReport { service, counts }]);
    let idle = || (Counts::default(), vec![]);
    assert_eq!(
        observed(a),
        [active(Service::Login), active(Service::Nodes), idle()]
    );
    assert_eq!(
        observed(b),
        [active(Service::Nodes), active(Service::Login), idle()]
    );
}

fn relay(node: u8, at: u64, sessions: u64, shares: u64, deltas: Option<(u64, u64)>) -> RelaySample {
    RelaySample {
        node: [node; 32],
        created_at: at + 120,
        reported_at: at,
        capacity_mbps: 100,
        active_sessions: sessions,
        resident_shares: shares,
        peak_5s_egress_bps: None,
        pool_full: None,
        interval: deltas.map(|(egress_bytes, refusals)| LoadInterval {
            seconds: std::num::NonZeroU64::new(30).unwrap(),
            egress_bytes,
            admission_refusals: refusals,
            connection_refusals: None,
        }),
    }
}

fn observe(activity: &mut Activity, sample: RelaySample) {
    activity.record(sample.reported_at, Outcome::from(sample));
}

fn latest(activity: &Activity, now: u64) -> Minute {
    activity
        .report(now)
        .minutes
        .into_iter()
        .last()
        .unwrap()
        .unwrap()
}

#[test]
fn relay_gauges_use_each_nodes_last_sample_but_refusals_are_deltas() {
    let mut activity = Activity::new(1_000);
    for sample in [
        relay(1, 1_000, 1, 8, None),
        relay(1, 1_060, 2, 32, Some((187, 3))),
        relay(2, 1_067, 4, 6, Some((93, 7))),
        relay(1, 1_090, 3, 0, Some((262, 1))),
        relay(3, 1_095, 5, 1, None),
    ] {
        observe(&mut activity, sample);
    }
    let report = activity.report(1_117);
    assert_eq!(report.total.requests, 5);
    let first = report.minutes[WINDOW_MINUTES - 2]
        .as_ref()
        .unwrap()
        .relay
        .unwrap();
    assert_eq!((first.reporting_relays, first.active_sessions), (1, 1));
    assert_eq!(first.resident_shares, 8);
    assert_eq!(first.intervals, None);
    let last = report.minutes[WINDOW_MINUTES - 1]
        .as_ref()
        .unwrap()
        .relay
        .unwrap();
    assert_eq!((last.reporting_relays, last.active_sessions), (3, 12));
    assert_eq!(last.resident_shares, 7);
    let rates = last.intervals.unwrap();
    assert_eq!(
        (
            rates.sampled_relays,
            rates.egress_bps,
            rates.admission_refusals
        ),
        (2, 95, 11)
    );
    assert_eq!(activity.report(1_117).minutes, report.minutes);
}

#[test]
fn relay_receipts_expire_with_api_minutes_and_keep_missing_distinct_from_zero() {
    let mut activity = Activity::new(1_000);
    observe(&mut activity, relay(1, 1_001, 0, 0, Some((0, 0))));
    let report = activity.report(1_900);
    let first = report.minutes[0].as_ref().unwrap();
    assert_eq!(first.total.requests, 1);
    let idle = first.relay.unwrap();
    assert_eq!(idle.active_sessions, 0);
    assert_eq!(idle.resident_shares, 0);
    assert_eq!(idle.intervals.unwrap().egress_bps, 0);
    assert_eq!(idle.intervals.unwrap().admission_refusals, 0);
    assert_eq!(latest(&activity, 1_900).relay, None);
    assert!(
        activity
            .report(1_901)
            .minutes
            .iter()
            .flatten()
            .all(|m| m.relay.is_none())
    );
    observe(&mut activity, relay(1, 1_901, 7, 2, None));
    assert_eq!(latest(&activity, 1_901).relay.unwrap().active_sessions, 7);
    assert_eq!(latest(&Activity::new(1_901), 1_901).relay, None);
}

#[test]
fn same_second_snapshots_update_gauges_without_erasing_the_interval() {
    let mut activity = Activity::new(500);
    observe(&mut activity, relay(1, 510, 1, 9, Some((37, 5))));
    observe(
        &mut activity,
        RelaySample {
            reported_at: 510,
            ..relay(1, 511, 3, 2, None)
        },
    );
    let minute = latest(&activity, 559);
    assert_eq!(minute.total.requests, 2);
    let total = minute.relay.unwrap();
    assert_eq!(total.active_sessions, 3);
    assert_eq!(total.resident_shares, 2);
    assert_eq!(total.intervals.unwrap().egress_bps, 10);
    assert_eq!(total.intervals.unwrap().admission_refusals, 5);
}
