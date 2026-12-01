use super::{ALIPAY_URL, Coin, KOFI_URL, Payment, artwork, code};
use crate::localization::Language;
use gpui::{DevicePixels, SvgRenderer};
use std::sync::Arc;
use windshare_ui::{Assets, QrCodeImage};

#[test]
fn default_payment_follows_language() {
    assert_eq!(
        Payment::default_for(Language::SimplifiedChinese),
        Payment::Alipay
    );
    assert_eq!(Payment::default_for(Language::English), Payment::Kofi);
}

#[test]
fn bundled_payment_payloads_encode_to_qr() {
    assert!(QrCodeImage::encode(ALIPAY_URL).is_ok());
    assert!(QrCodeImage::encode(KOFI_URL).is_ok());
    for coin in Coin::ALL {
        assert!(QrCodeImage::encode(coin.wallet().address).is_ok());
    }
}

#[test]
fn bundled_payment_marks_parse_as_vector_artwork() {
    let marks = artwork::decode_marks().expect("bundled payment marks must parse");
    assert_eq!(marks.len(), 10);
}

#[test]
fn bundled_wechat_reward_decodes_as_png() {
    let image = code::decode_wechat_reward(SvgRenderer::new(Arc::new(Assets)))
        .expect("bundled WeChat reward image must decode");
    let size = image.size(0);
    assert!(size.width > DevicePixels(0) && size.height > DevicePixels(0));
}
