use super::{ALIPAY_URL, Coin, KOFI_URL, Payment};
use gpui::{App, Div, Image, ImageFormat, RenderImage, div, img, prelude::*, px, rgb};
use std::sync::{Arc, LazyLock, OnceLock};
use windshare_ui::{QrCodeImage, Theme};

const CODE_SIDE: f32 = 232.;
const SQUARE_FRAME_RADIUS: f32 = 14.;
const CODE_GROUND: u32 = 0xff_ffff;

static ALIPAY_QR: LazyLock<QrCodeImage> = LazyLock::new(|| {
    QrCodeImage::encode(ALIPAY_URL).expect("bundled Alipay URL must fit a QR code")
});

static KOFI_QR: LazyLock<QrCodeImage> =
    LazyLock::new(|| QrCodeImage::encode(KOFI_URL).expect("bundled Ko-fi URL must fit a QR code"));

static WECHAT_REWARD: OnceLock<Arc<RenderImage>> = OnceLock::new();

static WALLETS: LazyLock<[(Coin, QrCodeImage); Coin::ALL.len()]> = LazyLock::new(|| {
    // Bind codes to coins rather than picker positions; copy and scan share one address.
    Coin::ALL.map(|coin| {
        let code = QrCodeImage::encode(coin.wallet().address)
            .expect("bundled wallet address must fit a QR code");
        (coin, code)
    })
});

fn wechat_reward(cx: &App) -> Arc<RenderImage> {
    WECHAT_REWARD
        .get_or_init(|| {
            // Decode the bundled PNG synchronously once so switching to WeChat paints on frame 0
            // without a blank flash while GPUI's async image loader finishes.
            Image::from_bytes(
                ImageFormat::Png,
                include_bytes!("../../../assets/payments/wechat.png").to_vec(),
            )
            .to_image_data(cx.svg_renderer())
            .expect("bundled WeChat reward image must be valid PNG")
        })
        .clone()
}

fn square_plate(base: Div, code: &QrCodeImage) -> Div {
    // GPUI's overflow_hidden clips to a rectangle; round the QR child to match the frame
    // so its white ground never bleeds outside the border corners on dark surfaces.
    base.rounded(px(SQUARE_FRAME_RADIUS))
        .child(code.view(CODE_SIDE).rounded(px(SQUARE_FRAME_RADIUS)))
}

pub(super) fn plate(theme: Theme, payment: Payment, cx: &App) -> Div {
    let base = div()
        .size(px(CODE_SIDE))
        .flex_shrink_0()
        .overflow_hidden()
        .border_1()
        .border_color(theme.border())
        .bg(rgb(CODE_GROUND));
    match payment {
        Payment::Alipay => square_plate(base, &ALIPAY_QR),
        // WeChat's reward code is a circular radial mark, not a square QR code; frame it
        // concentrically so the white quiet zone stays even around the whole perimeter.
        Payment::WeChat => base
            .rounded_full()
            .child(img(wechat_reward(cx)).size_full().rounded_full()),
        Payment::Kofi => square_plate(base, &KOFI_QR),
        Payment::Crypto(coin) => square_plate(
            base,
            &WALLETS
                .iter()
                .find(|(currency, _)| *currency == coin)
                .expect("every supported coin has a QR code")
                .1,
        ),
    }
}
