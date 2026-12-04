use super::{content_path_text, file_icon_for_name, short_folder_name};
use crate::localization::Text;
use windshare_host::ReceiveContentPath;
use windshare_ui::{Icon, Tone};

#[test]
fn file_icon_classifies_media_and_generic_files() {
    assert!(matches!(
        file_icon_for_name("sunset.PNG"),
        (Icon::Image, Tone::Peach)
    ));
    assert!(matches!(
        file_icon_for_name("track.flac"),
        (Icon::Music, Tone::Lavender)
    ));
    assert!(matches!(
        file_icon_for_name("archive.tar.gz"),
        (Icon::File, Tone::Blue)
    ));
}

#[test]
fn content_path_maps_all_routes() {
    assert!(matches!(
        content_path_text(ReceiveContentPath::Direct),
        (Text::RouteDirect, Tone::Mint)
    ));
    assert!(matches!(
        content_path_text(ReceiveContentPath::Relay),
        (Text::RouteRelay, Tone::Neutral)
    ));
    assert!(matches!(
        content_path_text(ReceiveContentPath::DirectAndRelay),
        (Text::RouteParallel, Tone::Lavender)
    ));
}

#[test]
fn short_folder_name_extracts_leaf_and_sanitizes() {
    assert_eq!(short_folder_name(r"C:\Users\Alice\Downloads"), "Downloads");
    assert_eq!(short_folder_name("/home/alice/Saved"), "Saved");
}
