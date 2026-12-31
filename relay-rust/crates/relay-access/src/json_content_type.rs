const OWS: [char; 2] = [' ', '\t'];

/// Accept one application/json value. Fetch and proxies can join repeated fields
/// with a comma, which is only data inside a quoted parameter value.
pub fn is_json_content_type(header: Option<&str>) -> bool {
    let Some(value) = header else { return false };
    let (media, mut rest) = value.split_at(value.find(';').unwrap_or(value.len()));
    if !media
        .trim_matches(OWS)
        .eq_ignore_ascii_case("application/json")
    {
        return false;
    }

    // RFC 9110 §5.6.6 allows an empty slot after a semicolon, but a named
    // parameter needs a value. No parameter can change the JSON admission rule.
    while let Some(slot) = rest.strip_prefix(';') {
        rest = slot.trim_start_matches(OWS);
        if rest.is_empty() || rest.starts_with(';') {
            continue;
        }
        let Some(tail) = after_parameter(rest) else {
            return false;
        };
        rest = tail.trim_start_matches(OWS);
    }
    rest.is_empty()
}

fn after_token(input: &str) -> Option<&str> {
    let rest = input
        .trim_start_matches(|c: char| c.is_ascii_alphanumeric() || "!#$%&'*+-.^_`|~".contains(c));
    (rest.len() < input.len()).then_some(rest)
}

fn after_parameter(input: &str) -> Option<&str> {
    let value = after_token(input)?.strip_prefix('=')?;
    let Some(quoted) = value.strip_prefix('"') else {
        return after_token(value);
    };
    let mut chars = quoted.chars();
    while let Some(c) = chars.next() {
        let literal = match c {
            '"' => return Some(chars.as_str()),
            '\\' => chars.next()?,
            _ => c,
        };
        if !matches!(literal, '\t' | ' '..='~' | '\u{80}'..='\u{ff}') {
            return None;
        }
    }
    None
}

#[cfg(test)]
#[path = "json_content_type_tests.rs"]
mod tests;
