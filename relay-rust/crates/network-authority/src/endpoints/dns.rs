use super::is_public_ip;
use serde::Deserialize;
use std::{fmt, net::IpAddr};

#[derive(Debug, PartialEq, Eq)]
pub enum DnsError {
    InvalidReply(String),
    NonPublicAddress(IpAddr),
}
impl fmt::Display for DnsError {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Self::InvalidReply(detail) => f.write_str(detail),
            Self::NonPublicAddress(address) => write!(f, "non-public node address {address}"),
        }
    }
}
impl std::error::Error for DnsError {}

#[derive(Deserialize)]
struct Reply {
    #[serde(rename = "Status")]
    status: u8,
    #[serde(rename = "TC")]
    truncated: bool,
    #[serde(rename = "Answer", default)]
    answers: Vec<Answer>,
}
#[derive(Deserialize)]
struct Answer {
    #[serde(rename = "type")]
    kind: u16,
    data: String,
}

pub fn public_answers(bytes: &[u8], kind: u16) -> Result<usize, DnsError> {
    let reply: Reply = serde_json::from_slice(bytes)
        .map_err(|error| DnsError::InvalidReply(format!("invalid DNS JSON reply: {error}")))?;
    if reply.truncated || reply.status != 0 {
        return Err(DnsError::InvalidReply(format!(
            "incomplete DNS answer (status {}, truncated {})",
            reply.status, reply.truncated
        )));
    }
    let mut count = 0;
    for entry in reply
        .answers
        .into_iter()
        .filter(|a| matches!(a.kind, 1 | 28))
    {
        let address: IpAddr = entry.data.parse().map_err(|error| {
            DnsError::InvalidReply(format!("invalid DNS address record: {error}"))
        })?;
        if !matches!(
            (entry.kind, address),
            (1, IpAddr::V4(_)) | (28, IpAddr::V6(_))
        ) {
            return Err(DnsError::InvalidReply("DNS address family mismatch".into()));
        }
        if !is_public_ip(address) {
            return Err(DnsError::NonPublicAddress(address));
        }
        count += usize::from(entry.kind == kind);
    }
    Ok(count)
}

#[cfg(test)]
#[path = "dns_tests.rs"]
mod tests;
