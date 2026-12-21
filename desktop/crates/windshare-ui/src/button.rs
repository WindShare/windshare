use crate::{Icon, StatefulHover, Theme, Tone, icon, typography::ControlText};
use gpui::{
    AnyElement, App, AppContext, ClickEvent, DefiniteLength, ElementId, FocusHandle, Pixels, Role,
    SharedString, Window, div, prelude::*, px,
};
use std::rc::Rc;

pub const LARGE_BUTTON_HEIGHT: f32 = 54.;
const REGULAR_BUTTON_HEIGHT: f32 = 44.;
pub const COMPACT_BUTTON_HEIGHT: f32 = 36.;
const QUIET_HOVER_OPACITY: f32 = 0.08;
const BUTTON_GROUP: &str = "windshare-button";

#[derive(Clone, Copy, Default)]
enum ButtonAlignment {
    #[default]
    Center,
    Start,
}

#[derive(Clone, Copy)]
enum ButtonSize {
    Small,
    Regular,
    Large,
}

type PressHandler = Rc<dyn Fn(&ClickEvent, &mut Window, &mut App)>;

enum ButtonLeading {
    Icon(Icon),
    Element(AnyElement),
}

#[derive(Clone, Copy, Default)]
pub enum ButtonStyle {
    Primary,
    Contrast,
    #[default]
    Secondary,
    Ghost,
    Quiet,
    Navigation,
    ActiveNavigation(Tone),
    Tinted(Tone),
}

struct ButtonColors {
    background: gpui::Hsla,
    foreground: gpui::Hsla,
    hover: gpui::Hsla,
    hover_foreground: gpui::Hsla,
    border: gpui::Hsla,
    focus: gpui::Hsla,
}

impl ButtonColors {
    fn glyph(&self, symbol: Icon, size: f32, tint_on_hover: bool) -> gpui::Svg {
        // GPUI paints SVGs with their own text color. Hovering the button's padding
        // must tint the icon just as hovering the glyph itself does.
        icon(symbol, size)
            .text_color(self.foreground)
            .when(tint_on_hover, |svg| {
                svg.group_hover(BUTTON_GROUP, |s| s.text_color(self.hover_foreground))
            })
    }
}

impl ButtonStyle {
    fn colors(self, theme: Theme) -> ButtonColors {
        match self {
            Self::Primary => ButtonColors {
                background: theme.action_surface(),
                foreground: theme.action_text(),
                hover: theme.action_hover(),
                hover_foreground: theme.action_text(),
                border: theme.action_surface(),
                focus: theme.action_text(),
            },
            Self::Contrast => ButtonColors {
                background: theme.text(),
                foreground: theme.canvas(),
                hover: theme.accent_text(),
                hover_foreground: theme.canvas(),
                border: theme.text(),
                focus: theme.accent_text(),
            },
            Self::Secondary => ButtonColors {
                background: theme.surface(),
                foreground: theme.text(),
                hover: Tone::Neutral.surface(theme),
                hover_foreground: theme.text(),
                border: theme.border(),
                focus: theme.focus_ring(),
            },
            Self::Ghost => ButtonColors {
                background: gpui::transparent_black(),
                foreground: theme.muted_text(),
                hover: theme.ghost_hover(),
                hover_foreground: theme.text(),
                border: gpui::transparent_black(),
                focus: theme.focus_ring(),
            },
            // Text actions on decorative surfaces should preserve the canvas beneath them.
            Self::Quiet => ButtonColors {
                background: gpui::transparent_black(),
                foreground: theme.muted_text(),
                hover: theme.accent_text().opacity(QUIET_HOVER_OPACITY),
                hover_foreground: theme.accent_text(),
                border: gpui::transparent_black(),
                focus: theme.focus_ring(),
            },
            Self::Navigation => ButtonColors {
                background: gpui::transparent_black(),
                foreground: theme.muted_text(),
                hover: theme.navigation_hover(),
                hover_foreground: theme.muted_text(),
                border: gpui::transparent_black(),
                focus: theme.focus_ring(),
            },
            Self::ActiveNavigation(tone) => ButtonColors {
                background: tone.navigation_surface(theme),
                foreground: tone.text(theme),
                hover: tone.accent(theme).opacity(0.35),
                hover_foreground: tone.text(theme),
                border: gpui::transparent_black(),
                focus: theme.focus_ring(),
            },
            Self::Tinted(tone) => ButtonColors {
                background: tone.surface(theme),
                foreground: tone.text(theme),
                hover: tone.accent(theme).opacity(0.35),
                hover_foreground: tone.text(theme),
                border: gpui::transparent_black(),
                focus: tone.text(theme),
            },
        }
    }
}

#[derive(IntoElement)]
#[must_use]
pub struct Button {
    id: ElementId,
    label: SharedString,
    leading: Option<ButtonLeading>,
    trailing: Option<Icon>,
    style: ButtonStyle,
    handler: Option<PressHandler>,
    size: ButtonSize,
    full_width: bool,
    alignment: ButtonAlignment,
    disabled: bool,
    tooltip: Option<SharedString>,
    focus: Option<FocusHandle>,
    min_width: Option<Pixels>,
    max_width: Option<DefiniteLength>,
}

impl Button {
    pub fn new(id: impl Into<ElementId>, label: impl Into<SharedString>) -> Self {
        Self {
            id: id.into(),
            label: label.into(),
            leading: None,
            trailing: None,
            style: ButtonStyle::default(),
            handler: None,
            size: ButtonSize::Regular,
            full_width: false,
            alignment: ButtonAlignment::default(),
            disabled: false,
            tooltip: None,
            focus: None,
            min_width: None,
            max_width: None,
        }
    }
    pub fn icon(mut self, icon: Icon) -> Self {
        self.leading = Some(ButtonLeading::Icon(icon));
        self
    }
    pub const fn trailing_icon(mut self, icon: Icon) -> Self {
        self.trailing = Some(icon);
        self
    }
    pub fn leading(mut self, element: impl IntoElement) -> Self {
        self.leading = Some(ButtonLeading::Element(element.into_any_element()));
        self
    }
    pub const fn style(mut self, style: ButtonStyle) -> Self {
        self.style = style;
        self
    }
    pub const fn full_width(mut self) -> Self {
        self.full_width = true;
        self
    }
    pub const fn align_start(mut self) -> Self {
        self.alignment = ButtonAlignment::Start;
        self
    }
    pub const fn min_width(mut self, width: Pixels) -> Self {
        self.min_width = Some(width);
        self
    }
    pub fn max_width(mut self, width: impl Into<DefiniteLength>) -> Self {
        self.max_width = Some(width.into());
        self
    }
    pub fn focus_handle(mut self, handle: &FocusHandle) -> Self {
        self.focus = Some(handle.clone());
        self
    }
    pub const fn large(mut self) -> Self {
        self.size = ButtonSize::Large;
        self
    }
    pub const fn compact(mut self) -> Self {
        self.size = ButtonSize::Small;
        self
    }
    pub const fn disabled(mut self, disabled: bool) -> Self {
        self.disabled = disabled;
        self
    }
    pub fn tooltip(mut self, text: impl Into<SharedString>) -> Self {
        self.tooltip = Some(text.into());
        self
    }
    pub fn on_press(self, f: impl Fn(&(), &mut Window, &mut App) + 'static) -> Self {
        self.on_press_with_event(move |_, window, cx| f(&(), window, cx))
    }
    pub fn on_press_with_event(
        mut self,
        f: impl Fn(&ClickEvent, &mut Window, &mut App) + 'static,
    ) -> Self {
        self.handler = Some(Rc::new(f));
        self
    }
}

impl RenderOnce for Button {
    fn render(self, window: &mut Window, cx: &mut App) -> impl IntoElement {
        let theme = Theme::current(window, cx);
        let colors = self.style.colors(theme);
        let handler = self.handler;
        let empty = self.label.is_empty();
        let tint_icons = !self.disabled && colors.foreground != colors.hover_foreground;
        let accessible_label = if empty {
            self.tooltip.clone().unwrap_or_else(|| {
                match &self.leading {
                    Some(ButtonLeading::Icon(icon)) => icon.name(),
                    _ => "Button",
                }
                .into()
            })
        } else {
            self.label.clone()
        };
        div()
            .id(self.id)
            .when(tint_icons, |el| el.group(BUTTON_GROUP))
            .role(Role::Button)
            .aria_label(accessible_label)
            .flex()
            .items_center()
            .justify_center()
            .gap(px(8.))
            .h(px(match self.size {
                ButtonSize::Small => COMPACT_BUTTON_HEIGHT,
                ButtonSize::Regular => REGULAR_BUTTON_HEIGHT,
                ButtonSize::Large => LARGE_BUTTON_HEIGHT,
            }))
            .when_some(self.max_width, |el, width| el.min_w_0().max_w(width))
            .when_some(self.min_width, gpui::Styled::min_w)
            .when(self.full_width, gpui::Styled::w_full)
            .when(matches!(self.alignment, ButtonAlignment::Start), |el| {
                el.justify_start()
            })
            .px(px(if empty { 9. } else { 16. }))
            .flex_shrink_0()
            .rounded(px(10.))
            .border_1()
            .border_color(colors.border)
            .bg(colors.background)
            .text_color(colors.foreground)
            .map(|element| {
                match self.size {
                    ButtonSize::Small => ControlText::Compact,
                    ButtonSize::Regular => ControlText::Regular,
                    ButtonSize::Large => ControlText::Large,
                }
                .apply(element)
            })
            .when(self.disabled, |el| el.opacity(0.4).cursor_not_allowed())
            .when(!self.disabled, |el| {
                el.cursor_pointer()
                    .focusable()
                    // GPUI takes tab participation from an explicit handle when present.
                    .when_some(self.focus, |el, handle| {
                        el.track_focus(&handle.tab_stop(true))
                    })
                    .tab_index(0)
                    .hover_tracked(window, |s| {
                        s.bg(colors.hover).text_color(colors.hover_foreground)
                    })
                    .active(|s| s.opacity(0.75))
                    .focus_visible(|s| s.border_color(colors.focus).shadow_sm())
                    // GPUI maps Enter/Space release to a click for focused elements.
                    // A separate key-down handler would activate toggles twice.
                    .on_click(move |event, window, cx| {
                        cx.stop_propagation();
                        if let Some(f) = &handler {
                            f(event, window, cx);
                        }
                    })
            })
            .when_some(self.tooltip, |el, text| {
                el.tooltip(move |_, cx| cx.new(|_| Tooltip(text.clone())).into())
            })
            .when_some(self.leading, |el, leading| match leading {
                ButtonLeading::Icon(symbol) => el.child(colors.glyph(
                    symbol,
                    if matches!(self.size, ButtonSize::Large) {
                        20.
                    } else {
                        18.
                    },
                    tint_icons,
                )),
                ButtonLeading::Element(element) => el.child(element),
            })
            .when(!empty, |el| {
                if self.max_width.is_some() {
                    el.child(div().min_w_0().truncate().child(self.label))
                } else {
                    el.child(self.label)
                }
            })
            .when_some(self.trailing, |el, symbol| {
                el.child(colors.glyph(symbol, 14., tint_icons))
            })
    }
}

pub fn text_tooltip(
    text: impl Into<SharedString>,
) -> impl Fn(&mut Window, &mut App) -> gpui::AnyView + 'static {
    let text = text.into();
    move |_, cx| cx.new(|_| Tooltip(text.clone())).into()
}

struct Tooltip(SharedString);
impl Render for Tooltip {
    fn render(&mut self, window: &mut Window, cx: &mut Context<Self>) -> impl IntoElement {
        let theme = Theme::current(window, cx);
        div()
            .max_w(px(480.))
            .px_3()
            .py_2()
            .rounded_lg()
            .bg(Tone::Mint.surface(theme))
            .border_1()
            .border_color(theme.border())
            .text_color(theme.text())
            .text_size(px(14.))
            .child(self.0.clone())
    }
}
