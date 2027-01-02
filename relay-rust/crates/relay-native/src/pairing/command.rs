use super::{Endpoint, Session, Shard, grant};
use crate::{environment::random, node::access};
use anyhow::{Result, anyhow, ensure};
use windshare_relay_pairing::{
    AttemptId, Control, Error, JoinCommand, SLOT_COUNT, SenderCommand, Slot, Socket, Token,
};

fn reservation() -> Result<(Slot, Token)> {
    let start = loop {
        let n = u16::from_be_bytes(random()?);
        if n < u16::MAX - u16::MAX % SLOT_COUNT {
            break Slot::new(n % SLOT_COUNT).expect("slot in shard");
        }
    };
    let token = Token::new(random()?).ok_or_else(|| anyhow!("zero lease entropy"))?;
    Ok((start, token))
}

impl Session {
    pub(super) fn check_access(&self, access: &access::Service) -> Result<()> {
        if let Endpoint::Sender(key) = self.endpoint {
            let mut state = self.shard.lock().expect("pairing shard");
            let now = state.clock.now();
            let fresh = grant(access, key, now, self.id).map_err(failure)?;
            state
                .service
                .refresh(now, self.id, fresh)
                .map_err(failure)?;
        }
        Ok(())
    }

    pub(super) fn command(&self, bytes: &[u8], access: &access::Service) -> Result<()> {
        match self.endpoint {
            Endpoint::Sender(key) => {
                let command =
                    SenderCommand::decode(bytes).map_err(|_| anyhow!("invalid sender command"))?;
                let issued = matches!(command, SenderCommand::Control(_, Control::Register(_)))
                    .then(reservation)
                    .transpose()?;
                self.transition(|state, id| {
                    let now = state.clock.now();
                    let fresh = grant(access, key, now, id)?;
                    state.service.refresh(now, id, fresh)?;
                    let result = state
                        .service
                        .sender_command(now, id, command, || issued.expect("registration"));
                    match result {
                        // A receiver can disappear while an answer is in flight.
                        // Other leases on this sender must keep working.
                        Err(Error::OutOfOrder) if matches!(command, SenderCommand::Routed(..)) => {
                            tracing::debug!(event = "pairing_stale_response", ?id);
                            Ok(None)
                        }
                        Err(Error::Backpressure(target)) if target != id => {
                            tracing::debug!(event = "pairing_slow_join", ?id, ?target);
                            state.writers.remove(&target);
                            Ok(None)
                        }
                        other => other,
                    }
                })
            }
            Endpoint::Join => {
                let command =
                    JoinCommand::decode(bytes).map_err(|_| anyhow!("invalid join command"))?;
                let attempt = matches!(command, JoinCommand::Join(..))
                    .then(|| {
                        AttemptId::new(random()?).ok_or_else(|| anyhow!("zero attempt entropy"))
                    })
                    .transpose()?;
                self.transition(|state, id| {
                    let now = state.clock.now();
                    state
                        .service
                        .join_command(now, id, command, || attempt.expect("new attempt"))
                        .map(Some)
                })
            }
        }
    }

    fn transition(
        &self,
        apply: impl FnOnce(&mut Shard, Socket) -> Result<Option<super::Frame>, Error>,
    ) -> Result<()> {
        let mut state = self.shard.lock().expect("pairing shard");
        ensure!(
            state.writers.contains_key(&self.id),
            "pairing socket closing"
        );
        let result = apply(&mut state, self.id).map(|frame| {
            if let Some(frame) = frame {
                state.dispatch(frame);
            }
        });
        state.close_pending();
        drop(state);
        result.map_err(failure)
    }
}

fn failure(reason: Error) -> anyhow::Error {
    anyhow!("pairing command refused: {reason:?}")
}
