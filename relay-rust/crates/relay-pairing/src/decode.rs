use super::{
    ATTEMPT_BYTES, AttemptId, Control, DELIVERY_OVERHEAD, Delivery, HEADER_BYTES, InvalidFrame,
    JoinCommand, Lease, MAX_DELIVERY, MAX_JOIN_COMMAND, MAX_SENDER_COMMAND, Mode, NonZeroU32,
    Recovery, Refusal, Response, Route, SLOT_BYTES, SenderCommand, Slot, TOKEN_BYTES, Token,
    VERSION,
};

fn take<'a, const N: usize>(bytes: &mut &'a [u8]) -> Result<&'a [u8; N], InvalidFrame> {
    let (head, tail) = bytes.split_first_chunk().ok_or(InvalidFrame)?;
    *bytes = tail;
    Ok(head)
}

fn number(bytes: &mut &[u8]) -> Result<NonZeroU32, InvalidFrame> {
    NonZeroU32::new(u32::from_be_bytes(*take(bytes)?)).ok_or(InvalidFrame)
}

fn slot(bytes: &mut &[u8]) -> Result<Slot, InvalidFrame> {
    let digits = take::<SLOT_BYTES>(bytes)?;
    if !digits.iter().all(u8::is_ascii_digit) {
        return Err(InvalidFrame);
    }
    Ok(Slot(
        digits
            .iter()
            .fold(0, |acc, digit| acc * 10 + u16::from(digit - b'0')),
    ))
}

fn lease(bytes: &mut &[u8]) -> Result<Lease, InvalidFrame> {
    Ok(Lease {
        slot: slot(bytes)?,
        token: Token::new(*take::<TOKEN_BYTES>(bytes)?).ok_or(InvalidFrame)?,
    })
}

fn attempt(bytes: &mut &[u8]) -> Result<AttemptId, InvalidFrame> {
    AttemptId::new(*take::<ATTEMPT_BYTES>(bytes)?).ok_or(InvalidFrame)
}

fn exact<const N: usize>(bytes: &[u8]) -> Result<&[u8; N], InvalidFrame> {
    bytes.try_into().map_err(|_| InvalidFrame)
}

fn response(kind: u8, body: &[u8]) -> Result<Response<'_>, InvalidFrame> {
    Ok(match kind {
        0x10 => Response::Answer(exact(body)?),
        0x11 if body.len() > DELIVERY_OVERHEAD && body.len() <= MAX_DELIVERY => {
            Response::Deliver(Delivery(body))
        }
        0x12 => Response::SupplyProof(exact(body)?),
        0x13 => Response::Refuse(match body {
            [1] => Refusal::Unavailable,
            [2] => Refusal::Busy,
            [3] => Refusal::RateLimited,
            _ => return Err(InvalidFrame),
        }),
        0x14 if body.is_empty() => Response::Finish,
        _ => return Err(InvalidFrame),
    })
}

fn control(kind: u8, mut body: &[u8]) -> Result<Control, InvalidFrame> {
    let result = match kind {
        0x01 => Control::Register(match *take::<1>(&mut body)? {
            [1] => Mode::Single,
            [2] => Mode::Reusable,
            _ => return Err(InvalidFrame),
        }),
        0x02 => Control::Activate(lease(&mut body)?),
        0x03 => Control::Renew(lease(&mut body)?),
        0x04 => Control::Resume(lease(&mut body)?, number(&mut body)?),
        0x05 => Control::Release(lease(&mut body)?),
        _ => return Err(InvalidFrame),
    };
    if body.is_empty() {
        Ok(result)
    } else {
        Err(InvalidFrame)
    }
}

fn frame(bytes: &[u8], limit: usize) -> Result<(u8, &[u8]), InvalidFrame> {
    let Some((&[VERSION, kind], body)) = bytes.split_first_chunk::<HEADER_BYTES>() else {
        return Err(InvalidFrame);
    };
    if bytes.len() > limit {
        return Err(InvalidFrame);
    }
    Ok((kind, body))
}

impl<'a> SenderCommand<'a> {
    /// # Errors
    /// Reject non-canonical commands before any lease lookup or allocation.
    pub fn decode(bytes: &'a [u8]) -> Result<Self, InvalidFrame> {
        let (kind, mut body) = frame(bytes, MAX_SENDER_COMMAND)?;
        if kind < 0x10 {
            return Ok(Self::Control(number(&mut body)?, control(kind, body)?));
        }
        let route = Route {
            lease: lease(&mut body)?,
            attempt: attempt(&mut body)?,
        };
        Ok(Self::Routed(route, response(kind, body)?))
    }
}

impl<'a> JoinCommand<'a> {
    /// # Errors
    /// Reject wrong-direction, malformed or oversized frames.
    pub fn decode(bytes: &'a [u8]) -> Result<Self, InvalidFrame> {
        let (kind, mut body) = frame(bytes, MAX_JOIN_COMMAND)?;
        Ok(match kind {
            0x81 => Self::Join(slot(&mut body)?, exact(body)?),
            0x82 => {
                let slot = slot(&mut body)?;
                let id = attempt(&mut body)?;
                if !body.is_empty() {
                    return Err(InvalidFrame);
                }
                Self::Rejoin(slot, id)
            }
            0x83 => Self::Prove(exact(body)?),
            0x84 => {
                let request = Recovery(exact(body)?);
                number(&mut body)?;
                Self::Recover(request)
            }
            0x85 => Self::Acknowledge(exact(body)?),
            _ => return Err(InvalidFrame),
        })
    }
}
