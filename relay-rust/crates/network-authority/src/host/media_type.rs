use mediatype::{
    MediaType,
    names::{APPLICATION, JSON},
};

/// Parses a single RFC 9110 `application/json` media type.
///
/// Proxies and Fetch `Headers` can fold duplicate `Content-Type` fields after
/// a parameter. Only a quoted parameter can legitimately contain a comma in a
/// single media type.
pub fn is_json(content_type: Option<&str>) -> bool {
    content_type.is_some_and(|value| {
        MediaType::parse(value.trim_matches([' ', '\t']))
            .is_ok_and(|media| media.essence() == MediaType::new(APPLICATION, JSON))
    })
}

#[cfg(test)]
#[path = "media_type_tests.rs"]
mod tests;
