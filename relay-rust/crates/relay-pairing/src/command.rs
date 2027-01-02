//! Decode and prepare entropy before entering a native shard lock. Both
//! hosts use the same wire admission and stale-response rules.
use crate::{
    ATTEMPT_BYTES, AttemptId, Control, Error, Frame, JoinCommand, SLOT_COUNT, SenderCommand,
    Service, Slot, Socket, TOKEN_BYTES, Token, rate::Meter,
};
use core::time::Duration;

const BURST: Duration = Duration::from_secs(1);
const COMMANDS_PER_SEC: u32 = 128;
const BYTES_PER_SEC: u32 = 256 << 10;

/// Charge even stale or malformed messages that consume no forwarding budget.
#[derive(Default)]
pub struct InputBudget(Meter);

impl InputBudget {
    pub fn admit(&mut self, now: Duration, bytes: usize) -> bool {
        let Ok(bytes) = u32::try_from(bytes) else {
            return false;
        };
        let cost = (BURST / COMMANDS_PER_SEC).max((BURST / BYTES_PER_SEC) * bytes);
        self.0.take(now, cost, BURST)
    }
}

#[derive(Debug, PartialEq, Eq)]
pub enum PrepareError {
    InvalidFrame,
    Entropy,
}

enum Action<'a> {
    Sender(SenderCommand<'a>, Option<(Slot, Token)>),
    Join(JoinCommand<'a>, Option<AttemptId>),
}

pub struct Command<'a>(Action<'a>);

impl<'a> Command<'a> {
    /// # Errors
    /// Invalid frame or failure of the host's secure random source.
    pub fn prepare<E>(
        bytes: &'a [u8],
        mut fill: impl FnMut(&mut [u8]) -> Result<(), E>,
    ) -> Result<Self, PrepareError> {
        let mut random = |bytes: &mut [u8]| fill(bytes).map_err(|_| PrepareError::Entropy);
        // The command families are disjoint. Dispatch checks the admitted
        // socket role independently, even after a hibernation wake.
        if let Ok(command) = JoinCommand::decode(bytes) {
            let attempt = matches!(command, JoinCommand::Join(..))
                .then(|| {
                    let mut id = [0; ATTEMPT_BYTES];
                    random(&mut id)?;
                    AttemptId::new(id).ok_or(PrepareError::Entropy)
                })
                .transpose()?;
            return Ok(Self(Action::Join(command, attempt)));
        }
        let command = SenderCommand::decode(bytes).map_err(|_| PrepareError::InvalidFrame)?;
        let issued = matches!(command, SenderCommand::Control(_, Control::Register(_)))
            .then(|| {
                let origin = loop {
                    let mut bytes = [0; 2];
                    random(&mut bytes)?;
                    let n = u16::from_be_bytes(bytes);
                    if n < u16::MAX - u16::MAX % SLOT_COUNT {
                        break Slot(n % SLOT_COUNT);
                    }
                };
                let mut bytes = [0; TOKEN_BYTES];
                random(&mut bytes)?;
                Ok((origin, Token::new(bytes).ok_or(PrepareError::Entropy)?))
            })
            .transpose()?;
        Ok(Self(Action::Sender(command, issued)))
    }

    /// # Errors
    /// Invalid socket, role, request order or exhausted output budget.
    #[expect(
        clippy::missing_panics_doc,
        reason = "only prepare constructs actions and supplies the corresponding issuance"
    )]
    pub fn dispatch(
        self,
        service: &mut Service,
        now: Duration,
        socket: Socket,
    ) -> Result<Option<Frame>, Error> {
        match self.0 {
            Action::Join(command, id) => service
                .join_command(now, socket, command, || id.expect("join"))
                .map(Some),
            Action::Sender(command, issued) => {
                let result =
                    service.sender_command(now, socket, command, || issued.expect("registration"));
                match result {
                    // A receiver can disappear while an answer is in flight.
                    // Other leases on this sender must keep working.
                    Err(Error::OutOfOrder) if matches!(command, SenderCommand::Routed(..)) => {
                        Ok(None)
                    }
                    other => other,
                }
            }
        }
    }
}
