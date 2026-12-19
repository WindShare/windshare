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
}
