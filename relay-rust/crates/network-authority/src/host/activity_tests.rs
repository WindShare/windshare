use super::*;

#[test]
fn completed_requests_are_separated_by_service_and_outcome() {
    let mut activity = Activity::new(90);
    activity.record(100, Service::Registration, Outcome::Response(428));
    activity.record(100, Service::Registration, Outcome::AccountCreated);
    activity.record(100, Service::Registration, Outcome::Response(200));
    activity.record(100, Service::Login, Outcome::Response(403));
    activity.record(100, Service::Login, Outcome::Response(429));
    activity.record(100, Service::Accounts, Outcome::Response(503));
    activity.record(101, Service::Tickets, Outcome::HandlerError);
    activity.record(101, Service::Devices, Outcome::Response(400));
    activity.record(102, Service::Nodes, Outcome::Response(200));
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
fn rolling_window_expires_idle_slots_and_resets_on_reuse_and_restart() {
    let mut activity = Activity::new(1_000);
    let window = WINDOW_SECONDS as u64;
    activity.record(1_000, Service::Registration, Outcome::AccountCreated);
    activity.record(1_001, Service::Tickets, Outcome::Response(500));
    let last = 1_000 + window;
    assert_eq!(activity.report(last - 1).total.requests, 2);
    let report = activity.report(last);
    assert_eq!(report.covered_seconds, window);
    assert_eq!(report.total.requests, 1);
    assert_eq!(report.accounts_created, 0);
    activity.record(last, Service::Login, Outcome::Response(429));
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
    activity.record(10, Service::Registration, Outcome::AccountCreated);
    let startup = activity.report(10);
    assert_eq!(startup.covered_seconds, 0);
    assert_eq!(startup.minutes[WINDOW_MINUTES - 1].unwrap().requests, 1);

    let report = activity.report(130);
    let observed: Vec<_> = report.minutes.into_iter().flatten().collect();
    assert_eq!(
        observed,
        [
            Minute {
                first_second: 10,
                last_second: 10,
                requests: 1,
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
    activity.record(now - 900, Service::Registration, Outcome::AccountCreated);
    activity.record(now - 899, Service::Tickets, Outcome::HandlerError);
    activity.record(now - 60, Service::Registration, Outcome::AccountCreated);
    activity.record(now - 59, Service::Login, Outcome::Response(429));
    activity.record(now, Service::Accounts, Outcome::Response(500));
    activity.record(now, Service::Devices, Outcome::Response(428));
    let report = activity.report(now);
    let minutes = report.minutes.map(Option::unwrap);
    assert_eq!(minutes[0].first_second, now - 899);
    assert_eq!(minutes[0].server_errors, 1);
    assert_eq!(minutes[WINDOW_MINUTES - 2].accounts_created, 1);
    assert_eq!(
        minutes[WINDOW_MINUTES - 1],
        Minute {
            first_second: now - 59,
            last_second: now,
            requests: 3,
            server_errors: 1,
            rate_limited: 1,
            accounts_created: 0,
        }
    );
    let sum = |field: fn(&Minute) -> u32| minutes.iter().map(field).sum::<u32>();
    assert_eq!(sum(|m| m.requests), report.total.requests);
    assert_eq!(sum(|m| m.server_errors), report.total.server_errors);
    assert_eq!(sum(|m| m.rate_limited), report.total.rate_limited);
    assert_eq!(sum(|m| m.accounts_created), report.accounts_created);
    assert_eq!(report.total.requests, 5);
    assert_eq!(report.accounts_created, 1);
}
