use super::{Failure, ReleaseVersion, parse, proxy};
use ureq::{Proxy, ProxyProtocol};

fn route(settings: &[(&str, &str)]) -> Result<Option<Proxy>, Failure> {
    proxy::select(|name| {
        settings
            .iter()
            .find_map(|(key, value)| (*key == name).then(|| (*value).into()))
    })
}

#[test]
fn release_check_prefers_https_and_delegates_socks_dns() {
    let selected = route(&[
        ("ALL_PROXY", "socks5://fallback.example:1080"),
        ("https_proxy", "http://lowercase.example"),
        ("HTTPS_PROXY", "proxy.example:3128"),
    ])
    .unwrap()
    .unwrap();
    assert_eq!(selected.protocol(), ProxyProtocol::Http);
    assert_eq!(selected.host(), "proxy.example");
    assert_eq!(selected.port(), 3128);
    assert!(
        route(&[("HTTP_PROXY", "http://unused.example")])
            .unwrap()
            .is_none()
    );

    for scheme in ["socks5", "socks5h"] {
        let address = format!("{scheme}://user:p%40ss@[::1]:1080/");
        let selected = route(&[("HTTPS_PROXY", ""), ("all_proxy", &address)])
            .unwrap()
            .unwrap();
        assert_eq!(selected.protocol(), ProxyProtocol::Socks5h);
        assert!(!selected.resolve_target());
        assert_eq!(selected.password(), Some("p@ss"));
    }
}

#[test]
fn exclusions_apply_before_parsing_the_selected_proxy() {
    for rules in [
        "*",
        "API.GITHUB.COM",
        "other, github.com:443",
        ".github.com",
        "*.github.com",
    ] {
        assert!(
            route(&[("ALL_PROXY", "invalid:port"), ("no_proxy", rules)])
                .unwrap()
                .is_none()
        );
    }
    for rules in [
        "github.com:8443",
        ".api.github.com",
        "hub.com",
        "notgithub.com",
    ] {
        let selected = route(&[("ALL_PROXY", "https://proxy.example"), ("NO_PROXY", rules)])
            .unwrap()
            .unwrap();
        assert_eq!(selected.protocol(), ProxyProtocol::Https);
    }
}

#[test]
fn invalid_selected_proxy_never_falls_back_to_another_route() {
    for invalid in [
        "ftp://proxy.example",
        "http://:7777",
        "proxy.example:0",
        "proxy.example:65536",
        "socks5://proxy.example:",
        "http://user:password@proxy.example:bad",
        "http://proxy.example/path",
        "http://proxy.example?key=value",
    ] {
        assert!(matches!(
            route(&[
                ("HTTPS_PROXY", invalid),
                ("ALL_PROXY", "http://other.example")
            ]),
            Err(Failure::ProxyConfiguration)
        ));
    }
}

#[test]
fn only_published_stable_tags_are_accepted() {
    let response = br#"{"tag_name":"v1.2.3","draft":false,"prerelease":false,"html_url":"https://example.com","assets":[]}"#;
    assert_eq!(
        parse(response).unwrap(),
        ReleaseVersion::parse("v1.2.3").unwrap()
    );
    for invalid in [
        r#"{"tag_name":"v1.2.3","draft":true,"prerelease":false}"#,
        r#"{"tag_name":"v1.2.3","draft":false,"prerelease":true}"#,
        r#"{"tag_name":"v1.2.3-beta","draft":false,"prerelease":false}"#,
        r#"{"tag_name":"v1.2.3","prerelease":false}"#,
        r#"{"tag_name":123,"draft":false,"prerelease":false}"#,
        r#"{"message":"API rate limit exceeded"}"#,
        "<html>",
    ] {
        assert_eq!(
            parse(invalid.as_bytes()),
            Err(Failure::InvalidRelease),
            "{invalid}"
        );
    }
}
