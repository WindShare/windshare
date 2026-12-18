use super::*;
use crate::identifiers::{ShareInstance, StopId};

fn restarted() -> Incarnation {
    Incarnation::new([2; 16]).unwrap()
}

#[test]
fn every_interrupted_stop_stage_restores_cleanup_without_re_adopting_survivors() {
    let fixture = Fixture::new();
    for interrupted in [StopStep::Persist, StopStep::Retire, StopStep::Commit] {
        for survives in [false, true] {
            let mut original = fixture.engine();
            let published = fixture.register(&mut original);
            let mut work = stop(&fixture, &mut original, fixture.at);
            while work.step() != interrupted {
                work = advance(&mut original, work, fixture.at);
            }
            // The intent write reached storage, but any subsequent callback or
            // final write may have been lost. No stage stores completion early.
            let pending = work.pending();
            let owner = published.owner.connection();
            let surviving = if survives { &[owner][..] } else { &[] };
            let recovered_at = fixture.at.saturating_add(STOP_RETENTION);
            let (mut engine, action) = fixture
                .restore_at(Some(pending.record()), surviving, restarted(), recovered_at)
                .unwrap();
            let retire = StopWork::Retire(pending);
            assert_eq!(action, Action::Stop(retire));
            assert_eq!(pending.cleanup(), StopCleanup::Owner(owner));
            assert_fenced(&fixture, &mut engine, recovered_at);
            let observation = engine.observer.0[0];
            assert_eq!(observation.operation, Some(pending.id()));
            assert_eq!(observation.connection, Some(pending.id().connection()));
            assert_eq!(observation.incarnation, restarted());
            for old in [
                StopWork::Persist(pending),
                StopWork::Commit(StopCommit::new(pending, fixture.at)),
            ] {
                assert_eq!(
                    finish(&mut engine, old, StopResult::Complete, recovered_at),
                    Action::Refused(Refusal::StaleOperation)
                );
            }
            complete(&mut engine, retire, recovered_at);
            assert_eq!(engine.phase(), Phase::Stopped);
            assert_eq!(
                engine.receipt_expiry(),
                Some(recovered_at.saturating_add(STOP_RETENTION))
            );
        }
    }
}

#[test]
fn final_record_restores_stopped_even_when_its_commit_callback_was_lost() {
    let fixture = Fixture::new();
    let mut original = fixture.engine();
    fixture.register(&mut original);
    let persist = stop(&fixture, &mut original, fixture.at);
    let retire = advance(&mut original, persist, fixture.at);
    let commit = advance(&mut original, retire, fixture.at);
    // Host wrote the final record before crashing, without returning completion.
    let StopWork::Commit(receipt) = commit else {
        panic!("commit")
    };
    let stored = receipt.stopped().record();
    let (mut engine, action) = fixture.restore(Some(stored), restarted()).unwrap();
    assert_eq!(action, Action::None);
    assert_eq!(engine.phase(), Phase::Stopped);
    assert_eq!(
        finish(&mut engine, commit, StopResult::Complete, fixture.at),
        Action::Refused(Refusal::StaleOperation)
    );
    let retry_connection = connection(2, 2);
    let Action::Stopped(ack) = engine
        .handle(stop_event(&fixture, retry_connection), fixture.at)
        .action
    else {
        panic!("lost STOPPED is recovered by authenticated retry");
    };
    assert_eq!(ack.connection(), retry_connection);
    assert_eq!(engine.deadline(), None);
    assert_eq!(
        engine
            .handle(fixture.reserve_event(fixture.at), fixture.at)
            .action,
        Action::Refused(Refusal::Stopped)
    );
}

#[test]
fn stored_stop_preserves_reserved_handshake_and_rejects_both_old_incarnations() {
    let fixture = Fixture::new();
    let mut original = fixture.engine();
    let reservation = fixture.reserve(&mut original, connection(1, 1), fixture.at);
    let mut pending = stop(&fixture, &mut original, fixture.at).pending();
    // A restored handshake may carry an older identity than the STOP operation.
    pending.id.incarnation = restarted();
    assert_eq!(
        pending.cleanup(),
        StopCleanup::Reservation(reservation.id())
    );
    for incarnation in [pending.id().incarnation(), reservation.id().incarnation()] {
        assert_eq!(
            fixture.restore(Some(pending.record()), incarnation).err(),
            Some(RestoreError::ReusedIncarnation)
        );
    }
    let (mut engine, action) = fixture
        .restore(Some(pending.record()), Incarnation::new([3; 16]).unwrap())
        .unwrap();
    assert_eq!(action, Action::Stop(StopWork::Retire(pending)));
    assert_eq!(
        engine
            .handle(Event::OwnershipCommitted(reservation.id()), fixture.at)
            .action,
        Action::Refused(Refusal::StaleOperation)
    );
    complete(&mut engine, StopWork::Retire(pending), fixture.at);
}

#[test]
fn stop_callbacks_cannot_name_another_actor_connection_generation_or_operation() {
    let fixture = Fixture::new();
    let mut engine = fixture.engine();
    fixture.register(&mut engine);
    let work = stop(&fixture, &mut engine, fixture.at);
    let mut foreign = fixture.engine();
    foreign.incarnation = restarted();
    fixture.register(&mut foreign);
    let old = stop(&fixture, &mut foreign, fixture.at);
    let mut another_generation = work.pending();
    another_generation.id.connection.generation = NonZeroU64::new(2).unwrap();
    let mut another_sequence = work.pending();
    another_sequence.id.sequence = work.pending().id.sequence.checked_add(1).unwrap();
    for stale in [
        old,
        StopWork::Persist(another_generation),
        StopWork::Persist(another_sequence),
    ] {
        assert_eq!(
            finish(&mut engine, stale, StopResult::Complete, fixture.at),
            Action::Refused(Refusal::StaleOperation)
        );
    }
    assert_fenced(&fixture, &mut engine, fixture.at);
}

#[test]
fn authenticated_stop_must_match_actor_and_cannot_replace_another_authenticated_instance() {
    let fixture = Fixture::new();
    for wrong_relay in [false, true] {
        let (relay, share, refusal) = if wrong_relay {
            (
                RelayIdentity::new([9; 32]).unwrap(),
                fixture.share(),
                Refusal::WrongRelay,
            )
        } else {
            (
                fixture.relay(),
                ShareId::new([9; 12]).unwrap(),
                Refusal::WrongShare,
            )
        };
        let (mut engine, _) = ShareLifecycle::restore(
            relay,
            share,
            None,
            restarted(),
            Recorder::default(),
            fixture.at,
        )
        .unwrap();
        assert_eq!(
            engine
                .handle(stop_event(&fixture, connection(2, 1)), fixture.at)
                .action,
            Action::Refused(refusal)
        );
        assert_eq!(engine.phase(), Phase::Vacant);
    }

    let registration = fixture.init();
    let other = Registration::new(
        registration.registration().route(),
        ShareInstance::new([9; 16]).unwrap(),
        registration.registration().descriptor_digest(),
        registration.registration().resume_token_hash(),
    );
    let published = fixture.register(&mut fixture.engine());
    let route = PublishedRoute {
        attribution: crate::access::Attribution::Anonymous,
        relay: fixture.relay(),
        registration: other,
    };
    let owner = route.ownership(published.owner.epoch(), published.owner.connection());
    for stored in [
        Record::Published(OwnedRoute {
            route,
            epoch: owner.epoch(),
            owner: owner.connection(),
        }),
        Record::Grace(GraceRoute::new(
            route,
            owner,
            fixture.at.saturating_add(SENDER_GRACE),
        )),
    ] {
        let (mut engine, _) = fixture.restore(Some(stored), restarted()).unwrap();
        let before = engine.phase();
        assert_eq!(
            engine
                .handle(stop_event(&fixture, connection(2, 1)), fixture.at)
                .action,
            Action::Refused(Refusal::StopMismatch)
        );
        assert_eq!(engine.phase(), before);
    }
}

#[test]
fn a_refused_stop_still_expires_the_incumbent_and_sequence_exhaustion_never_wraps() {
    let fixture = Fixture::new();
    let mut engine = fixture.engine();
    let reservation = fixture.reserve(&mut engine, connection(1, 1), fixture.at);
    let deadline = reservation.deadline();
    engine.relay = RelayIdentity::new([9; 32]).unwrap();
    let effects = engine.handle(stop_event(&fixture, connection(2, 1)), deadline);
    assert_eq!(effects.action, Action::Refused(Refusal::WrongRelay));
    assert_eq!(
        effects.expiration,
        Some(Expiration::Released(reservation.id()))
    );
    assert_eq!(engine.phase(), Phase::Vacant);

    let mut engine = fixture.engine();
    fixture.register(&mut engine);
    engine.last_sequence = u64::MAX;
    assert_eq!(
        engine
            .handle(stop_event(&fixture, connection(2, 1)), fixture.at)
            .action,
        Action::Refused(Refusal::SequenceExhausted)
    );
    assert_eq!(engine.phase(), Phase::Published);
    assert_eq!(engine.last_sequence, u64::MAX);
}

#[test]
fn stop_retry_cannot_rewrite_a_stopping_or_stopped_identity() {
    let fixture = Fixture::new();
    let mut original = fixture.engine();
    fixture.register(&mut original);
    let pending = stop(&fixture, &mut original, fixture.at).pending();
    for other_instance in [false, true] {
        let mut other = pending;
        let reason = if other_instance {
            other.fact.share_instance = ShareInstance::new([9; 16]).unwrap();
            Refusal::StopMismatch
        } else {
            other.fact.stop_id = StopId::new([9; 16]).unwrap();
            Refusal::Stopped
        };
        for record in [
            other.record(),
            StopCommit::new(other, fixture.at).stopped().record(),
        ] {
            let (mut engine, _) = fixture.restore(Some(record), restarted()).unwrap();
            let before = engine.phase();
            assert_eq!(
                engine
                    .handle(stop_event(&fixture, connection(2, 1)), fixture.at)
                    .action,
                Action::Refused(reason)
            );
            assert_eq!(engine.phase(), before);
        }
    }
}

#[test]
fn retries_and_restoring_a_committed_receipt_preserve_its_expiry() {
    let fixture = Fixture::new();
    let mut engine = fixture.engine();
    fixture.register(&mut engine);
    let persist = stop(&fixture, &mut engine, fixture.at);
    let retire = advance(&mut engine, persist, fixture.at);
    let start = fixture.at.saturating_add(STOP_RETENTION);
    assert_fenced(&fixture, &mut engine, start);
    let commit = advance(&mut engine, retire, start);
    let StopWork::Commit(write) = commit else {
        panic!("commit")
    };
    let stopped = write.stopped();
    let end = UnixMillis(start.0 + 86_400_000);
    let before = UnixMillis(end.0 - 1);
    assert_eq!(stopped.expires_at(), end);
    assert_eq!(
        finish(&mut engine, commit, StopResult::Uncertain, before),
        Action::Stop(commit)
    );
    complete(&mut engine, commit, before);
    assert_eq!(engine.deadline(), None);

    let (mut restored, action) = fixture
        .restore_at(Some(stopped.record()), &[], restarted(), before)
        .unwrap();
    assert_eq!(action, Action::None);
    for relay in [&mut engine, &mut restored] {
        assert!(matches!(
            relay
                .handle(stop_event(&fixture, connection(3, 1)), before)
                .action,
            Action::Stopped(_)
        ));
        let effects = relay.handle(stop_event(&fixture, connection(4, 1)), end);
        assert_eq!(effects.action, Action::Refused(Refusal::NotFound));
        assert_eq!(effects.expiration, Some(Expiration::Stopped(stopped)));
        assert_eq!(relay.phase(), Phase::Vacant);
        assert!(matches!(
            relay.handle(fixture.reserve_event(end), end).action,
            Action::Reserved(_)
        ));
    }
    let (expired, action) = fixture
        .restore_at(Some(stopped.record()), &[], restarted(), end)
        .unwrap();
    assert_eq!(expired.phase(), Phase::Vacant);
    assert_eq!(action, Action::RemoveStopped(stopped));
}

#[test]
fn late_commit_confirmation_cleans_up_without_unfencing_uncertain_work() {
    let fixture = Fixture::new();
    let mut engine = fixture.engine();
    fixture.register(&mut engine);
    let persist = stop(&fixture, &mut engine, fixture.at);
    let retire = advance(&mut engine, persist, fixture.at);
    let commit = advance(&mut engine, retire, fixture.at);
    let end = fixture.at.saturating_add(STOP_RETENTION);
    assert_eq!(
        finish(&mut engine, commit, StopResult::Uncertain, end),
        Action::Stop(commit)
    );
    assert_fenced(&fixture, &mut engine, end);
    let effects = engine.handle(
        Event::StopFinished {
            work: commit,
            result: StopResult::Complete,
        },
        end,
    );
    assert!(matches!(effects.action, Action::Stopped(_)));
    assert!(matches!(effects.expiration, Some(Expiration::Stopped(_))));
    assert_eq!(engine.phase(), Phase::Vacant);
}
