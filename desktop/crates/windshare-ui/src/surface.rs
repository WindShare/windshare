use gpui::{Hsla, IntoElement, Path, Pixels, Point, Size, canvas, point, prelude::*, px};
use std::{
    f32::consts::{FRAC_PI_2, PI},
    sync::LazyLock,
    time::Instant,
};

#[cfg(test)]
#[path = "surface_tests.rs"]
mod tests;

const CORNER_SEGMENTS: u16 = 8;
const INDETERMINATE_CYCLE_SECS: f32 = 1.6;
const INDETERMINATE_MIN_WIDTH: f32 = 0.26;
const INDETERMINATE_EXTRA_WIDTH: f32 = 0.14;
const REDUCED_MOTION_SPAN: (f32, f32) = (0.34, 0.32);

static QUARTER_ARC: LazyLock<Vec<Point<f32>>> = LazyLock::new(|| {
    (0..=CORNER_SEGMENTS)
        .map(|step| {
            let angle = FRAC_PI_2 * f32::from(step) / f32::from(CORNER_SEGMENTS);
            let (sin, cos) = angle.sin_cos();
            point(cos, sin)
        })
        .collect()
});

static INDETERMINATE_EPOCH: LazyLock<Instant> = LazyLock::new(Instant::now);

/// A decorative rounded surface whose geometry retains fractional animation coordinates.
pub fn rounded_surface(
    size: Size<Pixels>,
    radius: Pixels,
    color: Hsla,
) -> impl IntoElement + Styled {
    sized_surface(move |_| size, radius, color)
}

pub fn progress_fill(fraction: f32, radius: Pixels, color: Hsla) -> impl IntoElement {
    sized_surface(
        move |track| gpui::size(track.width * fraction.clamp(0., 1.), track.height),
        radius,
        color,
    )
}

pub fn indeterminate_progress_fill(
    radius: Pixels,
    color: Hsla,
    reduced_motion: bool,
) -> impl IntoElement {
    canvas(
        |_, _, _| (),
        move |bounds, (), window, _| {
            if bounds.size.width <= px(0.) || bounds.size.height <= px(0.) {
                return;
            }
            let animate = !reduced_motion
                && window.is_visible()
                && window.is_window_active()
                && bounds.intersects(&window.content_mask().bounds);
            let phase = if animate {
                window.request_animation_frame();
                let elapsed = INDETERMINATE_EPOCH.elapsed().as_secs_f32();
                (elapsed / INDETERMINATE_CYCLE_SECS).fract()
            } else {
                0.
            };
            let (start_frac, width_frac) = indeterminate_pill_span(phase, !animate);
            let pill_left = bounds.origin.x + bounds.size.width * start_frac;
            let pill_width = bounds.size.width * width_frac;
            let fill_color = if animate { color } else { color.opacity(0.75) };
            paint_rounded_rect(
                pill_left,
                bounds.origin.y,
                pill_width,
                bounds.size.height,
                radius,
                fill_color,
                window,
            );
        },
    )
    .absolute()
    .inset_0()
    .size_full()
}

fn indeterminate_pill_span(phase: f32, still: bool) -> (f32, f32) {
    if still {
        return REDUCED_MOTION_SPAN;
    }
    let clamped = phase.clamp(0., 1.);
    let eased = 0.5f32.mul_add(-(clamped * PI).cos(), 0.5);
    let width = INDETERMINATE_EXTRA_WIDTH.mul_add((clamped * PI).sin(), INDETERMINATE_MIN_WIDTH);
    let start = (1. + width).mul_add(eased, -width);
    (start, width)
}

fn sized_surface(
    measure: impl Fn(Size<Pixels>) -> Size<Pixels> + 'static,
    radius: Pixels,
    color: Hsla,
) -> impl IntoElement + Styled {
    canvas(
        |_, _, _| (),
        move |bounds, (), window, _| {
            let size = measure(bounds.size);
            paint_rounded_rect(
                bounds.origin.x,
                bounds.origin.y,
                size.width,
                size.height,
                radius,
                color,
                window,
            );
        },
    )
    .absolute()
    .inset_0()
    .size_full()
}

fn paint_rounded_rect(
    left: Pixels,
    top: Pixels,
    width: Pixels,
    height: Pixels,
    radius: Pixels,
    color: Hsla,
    window: &mut gpui::Window,
) {
    if width <= px(0.) || height <= px(0.) {
        return;
    }
    let right = left + width;
    let bottom = top + height;
    let radius = radius.min(width / 2.).min(height / 2.);
    // Quad bounds are pixel-snapped, while analytic curve triangles are not
    // rendered consistently across GPUI backends. A convex mesh preserves both
    // fractional edges and round corners without per-frame tessellation.
    let mut path = Path::new(point(left + radius, top));
    for (corner, center) in [
        point(right - radius, top + radius),
        point(right - radius, bottom - radius),
        point(left + radius, bottom - radius),
        point(left + radius, top + radius),
    ]
    .into_iter()
    .enumerate()
    {
        for arc in QUARTER_ARC.iter() {
            let offset = match corner {
                0 => point(arc.y, -arc.x),
                1 => *arc,
                2 => point(-arc.y, arc.x),
                _ => point(-arc.x, -arc.y),
            };
            path.line_to(center + point(radius * offset.x, radius * offset.y));
        }
    }
    window.paint_path(path, color);
}
