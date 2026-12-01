use super::{ALIPAY_URL, Coin, KOFI_URL, Payment};
use crate::localization::Language;
use windshare_ui::QrCodeImage;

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
