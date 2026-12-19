use crate::Fault;

const MAX_MAILBOX_BYTES: usize = 254;
const MAX_LOCAL_PART_BYTES: usize = 64;
const MAX_DOMAIN_LABEL_BYTES: usize = 63;
const GMAIL_DOMAIN: &str = "gmail.com";

enum DomainAdmission {
    BuiltIn,
    OptIn,
}

impl DomainAdmission {
    fn allows<S: AsRef<str>>(self, domain: &str, extra_domains: &[S]) -> bool {
        match self {
            Self::BuiltIn => true,
            Self::OptIn => extra_domains
                .iter()
                .any(|extra| extra.as_ref().trim().eq_ignore_ascii_case(domain)),
        }
    }
}

enum IdentityRule {
    CaseInsensitive,
    PlusAlias,
    Gmail,
    Proton,
}

// Enabling delivery must never change which account an address recovers.
fn domain_policy(domain: &str) -> (DomainAdmission, IdentityRule) {
    use DomainAdmission::{BuiltIn, OptIn};
    use IdentityRule::{CaseInsensitive, Gmail, PlusAlias, Proton};

    match domain {
        GMAIL_DOMAIN | "googlemail.com" => (BuiltIn, Gmail),
        "proton.me" | "protonmail.com" => (BuiltIn, Proton),
        "pm.me" | "protonmail.ch" => (OptIn, Proton),
        "qq.com" | "vip.qq.com" | "foxmail.com" | "163.com" | "vip.163.com" | "126.com"
        | "188.com" | "yeah.net" | "sina.com" | "sina.cn" | "sohu.com" | "139.com" | "189.cn"
        | "aliyun.com" | "outlook.com" | "hotmail.com" | "live.com" | "live.cn" | "msn.com"
        | "icloud.com" | "me.com" | "mac.com" | "yahoo.com" | "yahoo.co.jp" | "aol.com"
        | "fastmail.com" => (BuiltIn, PlusAlias),
        // A custom domain can assign the tagged and untagged addresses to different people.
        _ => (OptIn, CaseInsensitive),
    }
}

impl IdentityRule {
    fn canonicalize(self, local: &str, domain: &str) -> String {
        let local = local.to_ascii_lowercase();
        let base = match local.split_once('+') {
            Some((prefix, _)) if !prefix.is_empty() => prefix,
            _ => local.as_str(),
        };
        let (identity_domain, compact) = match self {
            Self::CaseInsensitive => return format!("{local}@{domain}"),
            Self::PlusAlias => return format!("{base}@{domain}"),
            Self::Gmail => (GMAIL_DOMAIN, base.replace('.', "")),
            // Proton reserves punctuation variants, but the same username need not
            // be active on every domain. https://proton.me/support/change-username
            Self::Proton => (domain, base.replace(['.', '-', '_'], "")),
        };
        let identity = if compact.is_empty() { base } else { &compact };
        format!("{identity}@{identity_domain}")
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Mailbox {
    address: String,
    canonical: String,
}

impl Mailbox {
    /// # Errors
    /// Only consumer mailboxes on the supported provider domains can receive verification codes.
    pub fn parse(input: &str) -> Result<Self, Fault> {
        Self::parse_with_extra_domains(input, &[] as &[&str])
    }

    /// # Errors
    /// Rejects malformed addresses and domains outside the default provider allowlist
    /// and any operator-configured extra domains.
    pub fn parse_with_extra_domains<S: AsRef<str>>(
        input: &str,
        extra_domains: &[S],
    ) -> Result<Self, Fault> {
        let (local, domain) = parse_syntax(input)?;
        let (admission, identity) = domain_policy(&domain);
        if !admission.allows(&domain, extra_domains) {
            return Err(Fault::UnsupportedEmail);
        }
        let canonical = identity.canonicalize(local, &domain);
        Ok(Self {
            address: format!("{local}@{domain}"),
            canonical,
        })
    }

    /// Parses comma-separated operator-configured extra domains, ignoring blank or invalid entries.
    pub fn parse_extra_domains(raw: &str) -> Vec<String> {
        raw.split(',')
            .map(|entry| entry.trim().to_ascii_lowercase())
            .filter(|domain| valid_domain_name(domain))
            .collect()
    }

    pub fn as_str(&self) -> &str {
        &self.address
    }

    pub fn canonical(&self) -> &str {
        &self.canonical
    }

    // An operator may have disabled the old domain since the address was verified.
    pub(super) fn stored_identity(address: &str) -> Option<String> {
        let (local, domain) = parse_syntax(address).ok()?;
        let (_, identity) = domain_policy(&domain);
        Some(identity.canonicalize(local, &domain))
    }

    pub(super) fn into_address(self) -> String {
        self.address
    }
}

// The configured sender needs syntax validation without recipient admission or alias rules.
pub(crate) fn parse_syntax(input: &str) -> Result<(&str, String), Fault> {
    let input = input.trim();
    let (local, domain) = input.split_once('@').ok_or(Fault::InvalidEmail)?;
    let valid_local = !local.is_empty()
        && local.len() <= MAX_LOCAL_PART_BYTES
        && !local.starts_with('.')
        && !local.ends_with('.')
        && !local.contains("..")
        && local
            .bytes()
            .all(|b| b.is_ascii_alphanumeric() || b".!#$%&'*+-/=?^_`{|}~".contains(&b));
    let domain = domain.to_ascii_lowercase();
    if input.len() > MAX_MAILBOX_BYTES || !valid_local || !valid_domain_name(&domain) {
        return Err(Fault::InvalidEmail);
    }
    Ok((local, domain))
}

fn valid_domain_name(domain: &str) -> bool {
    !domain.is_empty()
        && domain.len() <= MAX_MAILBOX_BYTES
        && domain.contains('.')
        && domain
            .rsplit('.')
            .next()
            .is_some_and(|tld| tld.as_bytes().first().is_some_and(u8::is_ascii_alphabetic))
        && domain.split('.').all(|label| {
            !label.is_empty()
                && label.len() <= MAX_DOMAIN_LABEL_BYTES
                && !label.starts_with('-')
                && !label.ends_with('-')
                && label
                    .bytes()
                    .all(|byte| byte.is_ascii_alphanumeric() || byte == b'-')
        })
}
