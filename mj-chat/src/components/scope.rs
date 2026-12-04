//! Focus, event routing, and interaction state shared by the controls.

use crossterm::event::{
    Event, KeyCode, KeyEvent, KeyEventKind, KeyModifiers, MouseButton, MouseEventKind,
};
use rat_focus::{Focus, FocusBuilder, FocusFlag, HasFocus, Navigation};
use ratatui::layout::Rect;
use std::fmt;
use std::time::{Duration, Instant};

/// Maximum interval between completed clicks on the same list item.
pub const DOUBLE_CLICK_INTERVAL: Duration = Duration::from_millis(500);

/// Mouse activation follows the purpose of a list.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub enum ListActivation {
    /// Select on one click, activate on a second click (the default for pickers).
    #[default]
    DoubleClick,
    /// Run a command on one completed click.
    SingleClick,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct ClickTarget<K> {
    id: K,
    item: Option<usize>,
    area: Rect,
    revision: u64,
}

use crate::text_input::{EditOutcome, TextInput};

/// A user-visible edit delivered by a [`TextField`](super::TextField).
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum FieldEdit {
    /// A key event to pass to the readline editor.
    Key(KeyEvent),
    /// Text pasted into the field.
    Paste(String),
    /// A byte offset selected by clicking in the field.
    Cursor(usize),
}

/// The common interaction vocabulary emitted by a [`Form`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Interaction<K> {
    /// Activate a button or submit a text field.
    Activate(K),
    /// Toggle a checkbox or a multiple-choice row.
    Toggle(K),
    /// Select a row or tab.
    Select(K, usize),
    /// Accept the currently highlighted combobox option.
    ComboBoxCommit(K, usize),
    /// Dismiss an expanded combobox without changing its value.
    ComboBoxDismiss(K),
    /// Request completions for a path field.
    Complete(K),
    /// Accept the highlighted completion.
    PathCommit(K, usize),
    /// Close the completion popup without changing the value.
    PathDismiss(K),
    /// Edit a text field.
    Edit(K, FieldEdit),
    /// Escape requests dismissal of the active form.
    Cancel,
}

/// A small result which preserves both whether the event was consumed and a
/// typed action.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct EventResult<A> {
    /// Whether this handler took responsibility for the event. An event that
    /// was not consumed is offered to the next handler.
    pub consumed: bool,
    /// The screen-level action, when one was produced.
    pub action: Option<A>,
}

impl<A> EventResult<A> {
    /// An event which was not recognized by this form.
    #[must_use]
    pub const fn ignored() -> Self {
        Self {
            consumed: false,
            action: None,
        }
    }

    /// A consumed event which produced no action.
    #[must_use]
    pub const fn handled() -> Self {
        Self {
            consumed: true,
            action: None,
        }
    }

    /// A consumed event which carries an action for the owner to apply.
    #[must_use]
    pub const fn with_action(action: A) -> Self {
        Self {
            consumed: true,
            action: Some(action),
        }
    }

    /// Replaces the action while preserving whether the event was consumed.
    #[must_use]
    pub fn map_action<B>(self, map: impl FnOnce(A) -> B) -> EventResult<B> {
        EventResult {
            consumed: self.consumed,
            action: self.action.map(map),
        }
    }
}

/// The kind of behavior associated with a registered control.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum ControlKind {
    /// A push button.
    Button,
    /// A readline text field.
    TextField,
    /// A boolean checkbox.
    Checkbox,
    /// A vertically navigable list.
    ChoiceList {
        /// Number of rows.
        len: usize,
        /// Current row.
        selected: usize,
    },
    /// A scalar field with a popup list of choices.
    ComboBox {
        /// Number of options.
        len: usize,
        /// Current popup cursor.
        selected: usize,
        /// Whether the popup is expanded.
        expanded: bool,
    },
    /// A path text field with a popup of completions.
    PathField {
        /// Number of candidates in the popup.
        len: usize,
        /// Current popup cursor.
        selected: usize,
        /// Whether the popup is open.
        expanded: bool,
    },
    /// A horizontally navigable tab strip.
    Tabs {
        /// Number of tabs.
        len: usize,
        /// Current tab.
        selected: usize,
    },
}

impl ControlKind {
    fn is_button(self) -> bool {
        matches!(self, Self::Button)
    }

    fn is_field(self) -> bool {
        matches!(self, Self::TextField | Self::PathField { .. })
    }

    fn is_path_field(self) -> bool {
        matches!(self, Self::PathField { .. })
    }

    fn is_checkbox(self) -> bool {
        matches!(self, Self::Checkbox)
    }

    fn is_choice_list(self) -> bool {
        matches!(self, Self::ChoiceList { .. })
    }

    fn is_combo_box(self) -> bool {
        matches!(self, Self::ComboBox { .. })
    }

    fn is_tab_strip(self) -> bool {
        matches!(self, Self::Tabs { .. })
    }

    fn selected(self) -> Option<usize> {
        match self {
            Self::ChoiceList { selected, .. }
            | Self::ComboBox { selected, .. }
            | Self::PathField { selected, .. }
            | Self::Tabs { selected, .. } => Some(selected),
            _ => None,
        }
    }
}

#[derive(Debug, Clone)]
struct Control<K> {
    id: K,
    flag: FocusFlag,
    area: Rect,
    enabled: bool,
    active: bool,
    kind: ControlKind,
    uses_vertical_keys: bool,
    cursor_map: Vec<(u16, usize)>,
    multiline_cursor_map: Vec<(u16, u16, usize)>,
    editor_area: Rect,
    region_map: Vec<(u16, u16, usize)>,
    list_offset: usize,
    row_map: Vec<Option<usize>>,
    row_enabled: Vec<bool>,
    popup_area: Rect,
    popup_row_map: Vec<Option<usize>>,
    activation: ListActivation,
    contents: Vec<String>,
    identity: std::sync::Arc<str>,
    revision: u64,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PointerOwner<K> {
    Control(K),
    Dismiss,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum PointerHit<K> {
    Control(K),
    Dismiss,
}

impl<K> Control<K> {
    fn new(id: K, kind: ControlKind) -> Self {
        Self {
            id,
            flag: FocusFlag::default(),
            area: Rect::default(),
            enabled: true,
            active: true,
            kind,
            uses_vertical_keys: false,
            cursor_map: Vec::new(),
            multiline_cursor_map: Vec::new(),
            editor_area: Rect::default(),
            region_map: Vec::new(),
            list_offset: 0,
            row_map: Vec::new(),
            row_enabled: Vec::new(),
            popup_area: Rect::default(),
            popup_row_map: Vec::new(),
            activation: ListActivation::default(),
            contents: Vec::new(),
            identity: std::sync::Arc::from(""),
            revision: 0,
        }
    }
}

impl<K> HasFocus for Control<K> {
    fn build(&self, builder: &mut FocusBuilder) {
        builder.leaf_widget(self);
    }

    fn focus(&self) -> FocusFlag {
        self.flag.clone()
    }

    fn area(&self) -> Rect {
        self.area
    }

    fn navigable(&self) -> Navigation {
        if self.active && self.enabled {
            Navigation::Regular
        } else {
            Navigation::None
        }
    }
}

/// A persistent, screen-local collection of interactive controls.
///
/// Controls retain their identity when a screen redraws. Call [`begin_frame`](Self::begin_frame),
/// register controls in visual order while rendering, and finish with [`end_frame`](Self::end_frame).
/// The focus tree is rebuilt from the registrations and keeps the focused control when possible.
pub struct Form<K: Copy + Eq> {
    controls: Vec<Control<K>>,
    order: Vec<K>,
    last_order: Vec<K>,
    focus_tree: Focus,
    pointer_owner: Option<PointerOwner<K>>,
    dismiss_area: Rect,
    dismiss_enabled: bool,
    dismiss_active: bool,
    pending_focus: Option<K>,
    pressed_target: Option<ClickTarget<K>>,
    last_click: Option<(ClickTarget<K>, Instant)>,
    event_time: Instant,
    default_action: Option<K>,
    blocked_activation: Option<K>,
    viewport: Option<(super::FormViewport, u16)>,
    viewport_focus: Option<K>,
    viewport_reveal: bool,
    viewport_active: bool,
}

impl<K: Copy + Eq> Default for Form<K> {
    fn default() -> Self {
        Self::new()
    }
}

impl<K: Copy + Eq> Form<K> {
    /// Creates an empty form.
    #[must_use]
    pub fn new() -> Self {
        Self {
            controls: Vec::new(),
            order: Vec::new(),
            last_order: Vec::new(),
            focus_tree: Focus::default(),
            pointer_owner: None,
            dismiss_area: Rect::default(),
            dismiss_enabled: false,
            dismiss_active: false,
            pending_focus: None,
            pressed_target: None,
            last_click: None,
            event_time: Instant::now(),
            default_action: None,
            blocked_activation: None,
            viewport: None,
            viewport_focus: None,
            viewport_reveal: true,
            viewport_active: false,
        }
    }

    /// Begins a metadata update between frames, preserving the drawn hitboxes.
    ///
    /// The dismiss control stays active. Only rendering registers it, so
    /// deactivating it here would leave the title bar's × unclickable for every
    /// event handled between two frames. Whether it may be used is
    /// `dismiss_enabled`, which the owning dialog sets during the same update.
    pub fn begin_update(&mut self) {
        self.order.clear();
        for control in &mut self.controls {
            control.active = false;
        }
    }

    /// Marks the start of a render pass. Registrations from the previous pass are hidden.
    pub fn begin_frame(&mut self) {
        self.begin_update();
        self.viewport_active = false;
        for control in &mut self.controls {
            control.cursor_map.clear();
            control.multiline_cursor_map.clear();
            control.editor_area = Rect::default();
        }
    }

    /// Lays out this form's scrolling body. Focus changes reveal the entire
    /// half-open content row block; ordinary redraws preserve wheel scrolling.
    pub fn viewport(
        &mut self,
        area: Rect,
        content_height: u16,
        focused_block: Option<std::ops::Range<u16>>,
    ) -> super::FormViewport {
        // A newly focused control may not have registered in this render yet.
        let focused = self.pending_focus.or_else(|| self.focused());
        let reveal = self.viewport_reveal
            || self.viewport_focus != focused
            || self
                .viewport
                .is_some_and(|(previous, _)| previous.area() != area);
        let previous = self.viewport.map_or(0, |(viewport, _)| viewport.offset());
        let viewport = super::FormViewport::new(
            area,
            content_height,
            previous,
            if reveal { focused_block } else { None },
        );
        self.viewport = Some((viewport, content_height));
        self.viewport_active = true;
        self.viewport_focus = focused;
        self.viewport_reveal = false;
        viewport
    }

    /// Reveals the focused block on the next layout, even if focus did not change.
    /// Use after validation adds error or help rows beneath an existing field.
    pub fn reveal_focused(&mut self) {
        self.viewport_reveal = true;
    }

    /// Reserves vertical arrows for a field's editor or screen-owned history.
    /// TextField and PathField register TextInput's capability automatically;
    /// custom history owners set this after rendering and during declaration.
    pub fn set_field_uses_vertical_keys(&mut self, id: K, uses_vertical_keys: bool) {
        if let Some(control) = self.control_mut(id) {
            control.uses_vertical_keys = uses_vertical_keys;
        }
    }

    /// Marks the primary action without moving keyboard focus.
    pub fn set_default_action(&mut self, id: K) {
        self.default_action = Some(id);
    }

    pub fn is_default_action(&self, id: K) -> bool {
        self.default_action == Some(id)
    }

    /// Chooses command-menu or selection-list activation for a declared control.
    pub fn set_list_activation(&mut self, id: K, activation: ListActivation) {
        if let Some(control) = self.control_mut(id) {
            control.activation = activation;
        }
    }

    /// Identifies list contents independently of selection styling and redraws.
    /// Changing the items invalidates any gesture begun against the old items.
    pub fn set_list_contents(&mut self, id: K, contents: Vec<String>) {
        if let Some(control) = self.control_mut(id)
            && control.contents != contents
        {
            control.revision = control.revision.wrapping_add(1);
            control.contents = contents;
        }
    }

    /// Identifies domain items when distinct items can have identical visible labels.
    pub fn set_list_identity(&mut self, id: K, identity: String) {
        self.set_shared_list_identity(id, identity.into());
    }

    pub fn set_shared_list_identity(&mut self, id: K, identity: std::sync::Arc<str>) {
        if let Some(control) = self.control_mut(id)
            && !std::sync::Arc::ptr_eq(&control.identity, &identity)
            && control.identity != identity
        {
            control.revision = control.revision.wrapping_add(1);
            control.identity = identity;
        }
    }

    /// Returns the last registered hitbox area for `id`, if present.
    pub fn control_area(&self, id: K) -> Option<Rect> {
        self.control(id).map(|control| control.area)
    }

    /// Registers a control with its exact drawn hitbox.
    pub fn register(&mut self, id: K, kind: ControlKind, area: Rect, enabled: bool) {
        self.register_with_cursor_map(id, kind, area, enabled, Vec::new());
    }

    /// Registers the non-focusable upper-left dismissal target for a modal.
    ///
    /// The target is independent of regular controls so a footer Cancel button
    /// can retain its own hitbox and keyboard focus.
    pub fn register_dismiss(&mut self, area: Rect, enabled: bool) {
        self.dismiss_area = area;
        self.dismiss_enabled = enabled;
        self.dismiss_active = true;
    }

    /// Registers a control and the screen columns corresponding to field cursors.
    pub(crate) fn register_with_cursor_map(
        &mut self,
        id: K,
        kind: ControlKind,
        area: Rect,
        enabled: bool,
        cursor_map: Vec<(u16, usize)>,
    ) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        control.area = area;
        control.enabled = enabled;
        control.active = true;
        control.kind = kind;
        control.cursor_map = cursor_map;
        control.multiline_cursor_map.clear();
        control.editor_area = if kind.is_field() {
            area
        } else {
            Rect::default()
        };
        control.region_map.clear();
        control.list_offset = 0;
        control.row_map.clear();
        control.row_enabled.clear();
        control.popup_area = Rect::default();
        control.popup_row_map.clear();
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    pub(crate) fn register_with_regions(
        &mut self,
        id: K,
        kind: ControlKind,
        area: Rect,
        enabled: bool,
        region_map: Vec<(u16, u16, usize)>,
    ) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        control.area = area;
        control.enabled = enabled;
        control.active = true;
        control.kind = kind;
        control.cursor_map.clear();
        control.multiline_cursor_map.clear();
        control.editor_area = Rect::default();
        control.region_map = region_map;
        control.list_offset = 0;
        control.row_map.clear();
        control.row_enabled.clear();
        control.popup_area = Rect::default();
        control.popup_row_map.clear();
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    pub(crate) fn register_with_rows(
        &mut self,
        id: K,
        kind: ControlKind,
        area: Rect,
        enabled: bool,
        row_map: Vec<Option<usize>>,
        row_enabled: Vec<bool>,
    ) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        control.area = area;
        control.enabled = enabled;
        control.active = true;
        control.kind = kind;
        control.cursor_map.clear();
        control.multiline_cursor_map.clear();
        control.editor_area = Rect::default();
        control.region_map.clear();
        control.list_offset = 0;
        control.row_map = row_map;
        control.row_enabled = row_enabled;
        control.popup_area = Rect::default();
        control.popup_row_map.clear();
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    /// Registers the editor within a compound control without adding a tab stop.
    pub(crate) fn register_inline_editor(
        &mut self,
        id: K,
        area: Rect,
        cursor_map: Vec<(u16, usize)>,
    ) {
        if let Some(control) = self.control_mut(id) {
            control.editor_area = area;
            control.cursor_map = cursor_map;
            control.multiline_cursor_map.clear();
        }
    }

    /// Registers a scalar combobox field and, when expanded, its popup hitbox.
    pub(crate) fn register_combobox(
        &mut self,
        id: K,
        kind: ControlKind,
        area: Rect,
        enabled: bool,
        popup_area: Rect,
        popup_row_map: Vec<Option<usize>>,
    ) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        control.area = area;
        control.enabled = enabled;
        control.active = true;
        control.kind = kind;
        control.cursor_map.clear();
        control.multiline_cursor_map.clear();
        control.editor_area = Rect::default();
        control.region_map.clear();
        control.list_offset = 0;
        control.row_map.clear();
        control.row_enabled.clear();
        control.popup_area = popup_area;
        control.popup_row_map = popup_row_map;
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    /// Registers a popup anchored to a control that has already registered
    /// itself. Unlike [`register_combobox`](Self::register_combobox) this only
    /// adds the popup geometry, so a path field keeps the cursor map its text
    /// editor just registered.
    pub(crate) fn register_popup(
        &mut self,
        id: K,
        popup_area: Rect,
        popup_row_map: Vec<Option<usize>>,
    ) {
        if let Some(control) = self.control_mut(id) {
            control.popup_area = popup_area;
            control.popup_row_map = popup_row_map;
        }
    }

    /// Registers screen cells corresponding to cursors in a wrapped field.
    pub(crate) fn register_with_multiline_cursor_map(
        &mut self,
        id: K,
        kind: ControlKind,
        area: Rect,
        enabled: bool,
        cursor_map: Vec<(u16, u16, usize)>,
    ) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        control.area = area;
        control.enabled = enabled;
        control.active = true;
        control.kind = kind;
        control.cursor_map.clear();
        control.multiline_cursor_map = cursor_map;
        control.editor_area = if kind.is_field() {
            area
        } else {
            Rect::default()
        };
        control.region_map.clear();
        control.list_offset = 0;
        control.row_map.clear();
        control.row_enabled.clear();
        control.popup_area = Rect::default();
        control.popup_row_map.clear();
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    /// Registers a row of side-by-side columns the caller drew inside `area`,
    /// such as the bars of a chart. A click anywhere in `area` over a column's
    /// `(start, end)` screen span selects it, and the left and right arrows
    /// move the selection, the way they move a tab strip's.
    pub fn register_columns(
        &mut self,
        id: K,
        area: Rect,
        selected: usize,
        columns: &[(u16, u16)],
        enabled: bool,
    ) {
        let kind = ControlKind::Tabs {
            len: columns.len(),
            selected,
        };
        self.declare_with_enabled(id, kind, enabled);
        let regions = columns
            .iter()
            .enumerate()
            .map(|(index, (start, end))| (*start, *end, index))
            .collect();
        self.register_with_regions(id, kind, area, enabled, regions);
    }

    /// Declares a control for event handling before its first render.
    ///
    /// The declaration uses a zero geometry; a later render registration should replace it.
    pub fn declare(&mut self, id: K, kind: ControlKind) {
        self.declare_with_enabled(id, kind, true);
    }

    /// Declares a control for event handling with an explicit enabled state.
    pub fn declare_with_enabled(&mut self, id: K, kind: ControlKind, enabled: bool) {
        let index = self.ensure_control(id, kind);
        let control = &mut self.controls[index];
        if std::mem::discriminant(&control.kind) != std::mem::discriminant(&kind)
            || matches!(
                (control.kind, kind),
                (ControlKind::ChoiceList { len: before, .. }, ControlKind::ChoiceList { len: after, .. }) if before != after
            )
            || matches!(
                (control.kind, kind),
                (ControlKind::ComboBox { len: before, .. }, ControlKind::ComboBox { len: after, .. }) if before != after
            )
            || matches!(
                (control.kind, kind),
                (ControlKind::PathField { len: before, .. }, ControlKind::PathField { len: after, .. }) if before != after
            )
        {
            control.area = Rect::default();
            control.row_map.clear();
            control.row_enabled.clear();
            control.cursor_map.clear();
            control.multiline_cursor_map.clear();
            control.editor_area = Rect::default();
            control.list_offset = 0;
            control.popup_area = Rect::default();
            control.popup_row_map.clear();
        }
        control.active = true;
        control.enabled = enabled;
        control.kind = kind;
        if !self.order.contains(&id) {
            self.order.push(id);
        }
    }

    /// Removes all active controls while retaining their stable identities for future frames.
    pub fn clear(&mut self) {
        self.viewport = None;
        self.viewport_active = false;
        self.viewport_focus = None;
        self.viewport_reveal = true;
        self.cancel_pointer();
        self.order.clear();
        self.last_order.clear();
        self.pending_focus = None;
        self.pointer_owner = None;
        self.dismiss_area = Rect::default();
        self.dismiss_enabled = false;
        self.dismiss_active = false;
        for control in &mut self.controls {
            control.active = false;
            control.flag.clear();
            control.popup_area = Rect::default();
            control.popup_row_map.clear();
        }
        self.focus_tree.none();
    }

    /// Update choice availability after a background result without waiting
    /// for another render or invalidating the list's hitboxes.
    pub fn set_row_enabled(&mut self, id: K, enabled: Vec<bool>) {
        if let Some(control) = self.control_mut(id) {
            control.row_enabled = enabled;
        }
    }

    /// Clears hitboxes and cursor maps while retaining declarations and focus identities.
    pub fn reset_geometry(&mut self) {
        self.viewport_active = false;
        for control in &mut self.controls {
            control.area = Rect::default();
            control.cursor_map.clear();
            control.multiline_cursor_map.clear();
            control.editor_area = Rect::default();
            control.popup_area = Rect::default();
            control.popup_row_map.clear();
        }
        self.dismiss_area = Rect::default();
    }

    /// Rebuilds the focus tree and repairs focus after controls appeared or disappeared.
    pub fn end_frame(&mut self, initial: K) {
        let previous_focus = self.focused();
        if let Some(id) = self.pending_focus.or(previous_focus)
            && self
                .active_control(id)
                .is_some_and(|control| !control.enabled && control.kind.is_button())
        {
            self.blocked_activation = Some(id);
        }
        let previous_order = self.last_order.clone();
        let old_focus = std::mem::take(&mut self.focus_tree);
        let mut builder = FocusBuilder::new(Some(old_focus));
        for id in &self.order {
            if let Some(control) = self.active_control(*id) {
                builder.leaf_widget(control);
            }
        }
        self.focus_tree = builder.build();
        self.last_order.clone_from(&self.order);
        // Hosts clear geometry before rendering. Metadata reconciliation can run
        // in that interval; only removal or disabling cancels a captured press.
        self.pointer_owner = self
            .pointer_owner
            .filter(|owner| self.pointer_owner_is_eligible(*owner));

        let preserved = previous_focus.filter(|id| self.is_eligible(*id));
        let wanted = self
            .pending_focus
            .take()
            .filter(|id| self.is_eligible(*id))
            .or(preserved)
            .or_else(|| (previous_focus.is_none() && self.is_eligible(initial)).then_some(initial))
            .or_else(|| self.fallback(previous_focus, &previous_order));
        if let Some(id) = wanted.filter(|id| self.is_eligible(*id)) {
            self.focus(id);
        } else {
            self.focus_tree.none();
            self.pending_focus = None;
        }
    }

    /// Returns the focused control, if any.
    #[must_use]
    pub fn focused(&self) -> Option<K> {
        if let Some(id) = self.pending_focus.filter(|id| self.is_eligible(*id)) {
            return Some(id);
        }
        if let Some(flag) = self.focus_tree.focused() {
            return self
                .controls
                .iter()
                .find(|control| control.flag == flag)
                .map(|control| control.id);
        }
        self.pending_focus.filter(|id| self.is_eligible(*id))
    }

    /// Requests focus for a stable control id.
    pub fn focus(&mut self, id: K) {
        if self.focused() != Some(id) {
            self.viewport_reveal = true;
        }
        if let Some(control) = self.active_control(id).filter(|control| control.enabled) {
            if self.focus_tree.is_valid_widget(control) {
                self.focus_tree.focus(control);
                self.pending_focus = None;
            } else {
                self.pending_focus = Some(id);
            }
        } else {
            self.pending_focus = Some(id);
        }
    }

    /// Returns whether the given point is in any active control hitbox.
    #[must_use]
    pub fn contains(&self, x: u16, y: u16) -> bool {
        self.hit(x, y).is_some()
    }

    /// Handles keyboard and mouse input for the form.
    pub fn handle(&mut self, event: &Event) -> EventResult<Interaction<K>> {
        self.handle_at(event, Instant::now())
    }

    /// Handles input with an explicit monotonic time, also useful for deterministic tests.
    pub fn handle_at(&mut self, event: &Event, now: Instant) -> EventResult<Interaction<K>> {
        self.event_time = now;
        if matches!(
            event,
            Event::Resize(..) | Event::Paste(_) | Event::FocusLost
        ) || matches!(event, Event::Mouse(mouse) if matches!(mouse.kind,
                MouseEventKind::ScrollUp | MouseEventKind::ScrollDown
                | MouseEventKind::ScrollLeft | MouseEventKind::ScrollRight))
        {
            self.cancel_pointer();
        }
        if matches!(event, Event::Key(key) if key.code == KeyCode::Enter && key.kind == KeyEventKind::Press)
            && let Some(id) = self.blocked_activation
        {
            if !self.is_enabled(id) {
                return EventResult::handled();
            }
            self.focus(id);
            self.blocked_activation = None;
        } else if matches!(event, Event::Key(key) if key.kind == KeyEventKind::Press)
            || matches!(event, Event::Mouse(mouse) if matches!(mouse.kind, MouseEventKind::Down(_)))
        {
            self.blocked_activation = None;
        }
        self.handle_inner(event)
    }

    fn handle_inner(&mut self, event: &Event) -> EventResult<Interaction<K>> {
        if let Some(result) = self.handle_pointer(event) {
            return result;
        }
        if matches!(event, Event::Key(key) if key.kind == KeyEventKind::Press) {
            self.cancel_pointer();
        }
        if let Some(result) = self.handle_key(event) {
            return result;
        }
        if let Event::Paste(text) = event
            && let Some(id) = self.focused().filter(|id| self.kind(*id).is_field())
        {
            return EventResult::with_action(Interaction::Edit(id, FieldEdit::Paste(text.clone())));
        }
        EventResult::ignored()
    }

    /// Returns true while a mouse control owns a press/release gesture.
    #[must_use]
    pub fn captures_pointer(&self) -> bool {
        self.pointer_owner.is_some()
    }

    /// Cancels a captured mouse gesture.
    pub fn cancel_pointer(&mut self) {
        self.pointer_owner = None;
        self.pressed_target = None;
        self.last_click = None;
    }

    /// Whether the control is declared and accepts keyboard focus.
    #[must_use]
    pub fn is_enabled(&self, id: K) -> bool {
        self.is_eligible(id)
    }

    /// Returns whether a control currently has input focus.
    #[must_use]
    pub fn is_focused(&self, id: K) -> bool {
        self.is_eligible(id) && self.focused() == Some(id)
    }

    /// Returns whether a control currently owns a mouse press/release gesture.
    #[must_use]
    pub fn is_armed(&self, id: K) -> bool {
        self.pointer_owner == Some(PointerOwner::Control(id))
    }

    /// Returns whether the modal dismissal target owns an active press.
    #[must_use]
    pub fn dismiss_is_armed(&self) -> bool {
        self.pointer_owner == Some(PointerOwner::Dismiss)
    }

    /// Returns the current selection metadata for a list, combobox, or tab strip.
    #[must_use]
    pub fn selected(&self, id: K) -> Option<usize> {
        self.kind(id).selected()
    }

    /// Returns the first display row currently visible for a choice list.
    #[must_use]
    pub fn list_offset(&self, id: K) -> usize {
        self.control(id).map_or(0, |control| control.list_offset)
    }

    /// Updates selection metadata immediately, allowing batched key events before redraw.
    pub fn set_selected(&mut self, id: K, selected: usize) {
        if let Some(control) = self.control_mut(id) {
            control.kind = match control.kind {
                ControlKind::ChoiceList { len, .. } => ControlKind::ChoiceList {
                    len,
                    selected: selected.min(len.saturating_sub(1)),
                },
                ControlKind::Tabs { len, .. } => ControlKind::Tabs {
                    len,
                    selected: selected.min(len.saturating_sub(1)),
                },
                ControlKind::ComboBox { len, expanded, .. } => ControlKind::ComboBox {
                    len,
                    selected: selected.min(len.saturating_sub(1)),
                    expanded,
                },
                ControlKind::PathField { len, expanded, .. } => ControlKind::PathField {
                    len,
                    selected: selected.min(len.saturating_sub(1)),
                    expanded,
                },
                kind => kind,
            };
        }
    }

    pub(crate) fn set_list_offset(&mut self, id: K, offset: usize) {
        if let Some(control) = self.control_mut(id) {
            control.list_offset = offset;
        }
    }

    fn ensure_control(&mut self, id: K, kind: ControlKind) -> usize {
        if let Some(index) = self.controls.iter().position(|control| control.id == id) {
            index
        } else {
            self.controls.push(Control::new(id, kind));
            self.controls.len() - 1
        }
    }

    fn control(&self, id: K) -> Option<&Control<K>> {
        self.controls.iter().find(|control| control.id == id)
    }

    fn control_mut(&mut self, id: K) -> Option<&mut Control<K>> {
        self.controls.iter_mut().find(|control| control.id == id)
    }

    fn active_control(&self, id: K) -> Option<&Control<K>> {
        self.control(id).filter(|control| control.active)
    }

    fn kind(&self, id: K) -> ControlKind {
        self.control(id)
            .map_or(ControlKind::Button, |control| control.kind)
    }

    fn is_eligible(&self, id: K) -> bool {
        self.active_control(id)
            .is_some_and(|control| control.enabled)
    }

    fn dismiss_is_eligible(&self) -> bool {
        self.dismiss_active && self.dismiss_enabled
    }

    fn pointer_owner_is_eligible(&self, owner: PointerOwner<K>) -> bool {
        match owner {
            PointerOwner::Control(id) => self.is_eligible(id),
            PointerOwner::Dismiss => self.dismiss_is_eligible(),
        }
    }

    fn fallback(&self, previous_focus: Option<K>, previous_order: &[K]) -> Option<K> {
        let start = previous_focus
            .and_then(|id| previous_order.iter().position(|candidate| *candidate == id))
            .unwrap_or(0);
        self.order
            .iter()
            .skip(if previous_focus.is_some() { start } else { 0 })
            .chain(self.order.iter())
            .copied()
            .find(|id| self.is_eligible(*id))
    }

    fn hit(&self, x: u16, y: u16) -> Option<PointerHit<K>> {
        if self.dismiss_active && self.dismiss_area.contains((x, y).into()) {
            return Some(PointerHit::Dismiss);
        }
        // An open popup is painted over later controls, so it wins even when
        // its owner registered earlier in tab order.
        let controls = || {
            self.order
                .iter()
                .rev()
                .filter_map(|id| self.active_control(*id))
        };
        controls()
            .find(|control| control.popup_area.contains((x, y).into()))
            .or_else(|| controls().find(|control| control.area.contains((x, y).into())))
            .map(|control| PointerHit::Control(control.id))
    }

    fn handle_key(&mut self, event: &Event) -> Option<EventResult<Interaction<K>>> {
        let Event::Key(key) = event else { return None };
        if matches!(key.kind, KeyEventKind::Release) {
            return Some(if self.focused().is_some() {
                EventResult::handled()
            } else {
                EventResult::ignored()
            });
        }
        let is_press = matches!(key.kind, KeyEventKind::Press);
        let ordinary = !key
            .modifiers
            .intersects(KeyModifiers::CONTROL | KeyModifiers::ALT | KeyModifiers::SUPER);
        let focused = self.focused().filter(|id| self.is_eligible(*id));
        // Ctrl-Space asks a path field for completions. Some terminals send it
        // as NUL instead of a modified space, so both spellings are accepted;
        // neither survives the modifier gate below.
        if is_press
            && let Some(id) = focused
            && self.kind(id).is_path_field()
            && (key.code == KeyCode::Null
                || (key.modifiers == KeyModifiers::CONTROL && key.code == KeyCode::Char(' ')))
        {
            return Some(EventResult::with_action(Interaction::Complete(id)));
        }
        if ordinary && is_tab(*key) {
            if let Some(id) = focused
                && matches!(self.kind(id), ControlKind::PathField { expanded: true, .. })
            {
                // Tab still moves focus; the popup closes behind it.
                self.focus_pending_sibling(!is_back_tab(*key));
                return Some(EventResult::with_action(Interaction::PathDismiss(id)));
            }
            if let Some(id) = focused
                && let ControlKind::ComboBox {
                    selected,
                    expanded: true,
                    ..
                } = self.kind(id)
            {
                return Some(EventResult::with_action(Interaction::ComboBoxCommit(
                    id, selected,
                )));
            }
            self.focus_pending_sibling(!is_back_tab(*key));
            return Some(EventResult::handled());
        }
        if is_press && ordinary && key.code == KeyCode::Esc {
            if let Some(id) = focused
                && matches!(self.kind(id), ControlKind::ComboBox { expanded: true, .. })
            {
                return Some(EventResult::with_action(Interaction::ComboBoxDismiss(id)));
            }
            if let Some(id) = focused
                && matches!(self.kind(id), ControlKind::PathField { expanded: true, .. })
            {
                return Some(EventResult::with_action(Interaction::PathDismiss(id)));
            }
            return Some(EventResult::with_action(Interaction::Cancel));
        }

        let id = focused?;
        let kind = self.kind(id);
        if !is_press
            && ordinary
            && (key.code == KeyCode::Enter
                || key.code == KeyCode::Esc
                || (key.code == KeyCode::Char(' ') && !kind.is_field()))
        {
            return Some(EventResult::handled());
        }
        if ordinary
            && matches!(key.code, KeyCode::Up | KeyCode::Down)
            && (kind.is_button()
                || kind.is_checkbox()
                || matches!(
                    kind,
                    ControlKind::ComboBox {
                        expanded: false,
                        ..
                    }
                )
                || (kind.is_field()
                    && !matches!(kind, ControlKind::PathField { expanded: true, .. })
                    && !self.control(id)?.uses_vertical_keys))
        {
            self.focus_sibling(id, key.code == KeyCode::Down, false);
            return Some(EventResult::handled());
        }
        if kind.is_button() {
            if is_press
                && ordinary
                && (key.code == KeyCode::Enter || key.code == KeyCode::Char(' '))
            {
                return Some(EventResult::with_action(Interaction::Activate(id)));
            }
            if ordinary && (key.code == KeyCode::Left || key.code == KeyCode::Right) {
                self.focus_sibling(id, key.code == KeyCode::Right, true);
                return Some(EventResult::handled());
            }
            return None;
        }
        // An open completion popup takes the navigation keys and Enter; every
        // other key, including letters, stays text so typing keeps editing.
        if ordinary
            && let ControlKind::PathField {
                len,
                selected,
                expanded: true,
            } = kind
        {
            if is_press && key.code == KeyCode::Enter {
                return Some(EventResult::with_action(Interaction::PathCommit(
                    id, selected,
                )));
            }
            if !matches!(key.code, KeyCode::Char(_))
                && let Some(next) = list_selection(key.code, key.modifiers, selected, len)
            {
                self.set_selected(id, next);
                return Some(EventResult::with_action(Interaction::Select(id, next)));
            }
        }
        if kind.is_field() {
            if is_press && ordinary && key.code == KeyCode::Enter {
                return Some(EventResult::with_action(Interaction::Activate(id)));
            }
            return Some(EventResult::with_action(Interaction::Edit(
                id,
                FieldEdit::Key(*key),
            )));
        }
        if is_press
            && kind.is_checkbox()
            && ordinary
            && (key.code == KeyCode::Enter || key.code == KeyCode::Char(' '))
        {
            return Some(EventResult::with_action(Interaction::Toggle(id)));
        }
        if ordinary
            && let ControlKind::ComboBox {
                len,
                selected,
                expanded,
            } = kind
        {
            if is_press && matches!(key.code, KeyCode::Char(' ') | KeyCode::Enter) {
                return Some(if expanded {
                    EventResult::with_action(Interaction::ComboBoxCommit(id, selected))
                } else {
                    EventResult::with_action(Interaction::Activate(id))
                });
            }
            if expanded && let Some(next) = list_selection(key.code, key.modifiers, selected, len) {
                self.set_selected(id, next);
                return Some(EventResult::with_action(Interaction::Select(id, next)));
            }
        }
        // `ctrl+d` and `ctrl+u` page a list, so they are the one pair allowed
        // past the modifier gate; every other list key is unmodified.
        let list_page = key.modifiers == KeyModifiers::CONTROL
            && matches!(key.code, KeyCode::Char('d') | KeyCode::Char('u'));
        if (ordinary || list_page)
            && let ControlKind::ChoiceList { len, selected } = kind
        {
            if is_press && matches!(key.code, KeyCode::Char(' ') | KeyCode::Enter) {
                let control = self.control(id)?;
                let allowed = if control.row_map.is_empty() {
                    selected < len
                } else {
                    control
                        .row_map
                        .iter()
                        .position(|row| *row == Some(selected))
                        .is_some_and(|row| control.row_enabled.get(row).copied().unwrap_or(true))
                };
                return Some(if allowed {
                    EventResult::with_action(if key.code == KeyCode::Enter {
                        Interaction::Activate(id)
                    } else {
                        Interaction::Toggle(id)
                    })
                } else {
                    EventResult::handled()
                });
            }
            let next = self.list_selection(id, key.code, key.modifiers, selected, len);
            // At either end, arrows leave the list for the surrounding controls.
            // Follow selectable rows so disabled rows and section headers do
            // not trap focus before an unreachable first or last data index.
            if ordinary
                && matches!(key.code, KeyCode::Up | KeyCode::Down)
                && next.is_none_or(|next| next == selected)
                && self.focus_sibling(id, key.code == KeyCode::Down, false)
            {
                return Some(EventResult::handled());
            }
            if let Some(next) = next {
                self.set_selected(id, next);
                return Some(EventResult::with_action(Interaction::Select(id, next)));
            }
        }
        if ordinary
            && let ControlKind::Tabs { len, selected } = kind
            && let Some(next) = tab_selection(key.code, selected, len)
        {
            self.set_selected(id, next);
            return Some(EventResult::with_action(Interaction::Select(id, next)));
        }
        if is_press
            && ordinary
            && matches!(kind, ControlKind::Tabs { .. })
            && key.code == KeyCode::Enter
        {
            return Some(EventResult::with_action(Interaction::Activate(id)));
        }
        None
    }

    fn focus_sibling(&mut self, current: K, forward: bool, buttons_only: bool) -> bool {
        let Some(index) = self.order.iter().position(|id| *id == current) else {
            return false;
        };
        let indices = if forward {
            (index + 1..self.order.len())
                .chain(0..index)
                .collect::<Vec<_>>()
        } else {
            (0..index)
                .rev()
                .chain((index + 1..self.order.len()).rev())
                .collect::<Vec<_>>()
        };
        for candidate in indices {
            let id = self.order[candidate];
            if self.is_eligible(id) && (!buttons_only || self.kind(id).is_button()) {
                self.focus(id);
                return true;
            }
        }
        false
    }

    fn focus_pending_sibling(&mut self, forward: bool) -> bool {
        if self.focus_tree.focused().is_some() {
            let previous = self.focused();
            let changed = if forward {
                self.focus_tree.next()
            } else {
                self.focus_tree.prev()
            };
            self.viewport_reveal |= self.focused() != previous;
            return changed;
        }
        let current = self.pending_focus;
        let current_index =
            current.and_then(|id| self.order.iter().position(|candidate| *candidate == id));
        let candidates = if forward {
            current_index
                .map(|index| {
                    (index + 1..self.order.len())
                        .chain(0..=index)
                        .collect::<Vec<_>>()
                })
                .unwrap_or_else(|| (0..self.order.len()).collect())
        } else {
            current_index
                .map(|index| {
                    (0..index)
                        .rev()
                        .chain((index..self.order.len()).rev())
                        .collect::<Vec<_>>()
                })
                .unwrap_or_else(|| (0..self.order.len()).rev().collect())
        };
        if let Some(index) = candidates
            .into_iter()
            .find(|index| self.is_eligible(self.order[*index]))
        {
            self.focus(self.order[index]);
            return true;
        }
        false
    }

    fn list_selection(
        &self,
        id: K,
        code: KeyCode,
        modifiers: KeyModifiers,
        selected: usize,
        len: usize,
    ) -> Option<usize> {
        let control = self.control(id)?;
        if control.row_map.is_empty() {
            return list_selection(code, modifiers, selected, len);
        }
        let len = control.row_map.len();
        let current = control
            .row_map
            .iter()
            .position(|row| *row == Some(selected))
            .unwrap_or(0);
        let ctrl = modifiers.contains(KeyModifiers::CONTROL);
        let target = match code {
            KeyCode::Char('d') if ctrl => step_rows(control, current, selected, true, HALF_PAGE),
            KeyCode::Char('u') if ctrl => step_rows(control, current, selected, false, HALF_PAGE),
            _ if ctrl => None,
            KeyCode::Up | KeyCode::Char('k') => step_rows(control, current, selected, false, 1),
            KeyCode::Down | KeyCode::Char('j') => step_rows(control, current, selected, true, 1),
            KeyCode::Home => (0..len).find(|row| {
                control.row_enabled.get(*row).copied().unwrap_or(true)
                    && control.row_map[*row].is_some()
            }),
            KeyCode::End | KeyCode::Char('G') => (0..len).rev().find(|row| {
                control.row_enabled.get(*row).copied().unwrap_or(true)
                    && control.row_map[*row].is_some()
            }),
            KeyCode::PageUp => page_target(control, current, false),
            KeyCode::PageDown => page_target(control, current, true),
            _ => None,
        }?;
        control.row_map[target]
    }

    fn handle_pointer(&mut self, event: &Event) -> Option<EventResult<Interaction<K>>> {
        match event {
            Event::Mouse(mouse) => {
                let (x, y) = (mouse.column, mouse.row);
                if self.pointer_owner.is_some() {
                    match mouse.kind {
                        MouseEventKind::Drag(MouseButton::Left) | MouseEventKind::Moved => {
                            let owner = self.pointer_owner?;
                            if !self.pointer_owner_contains(owner, x, y)
                                || matches!(owner, PointerOwner::Control(id) if self.pressed_target.as_ref() != self.click_target(id, x, y).as_ref())
                            {
                                self.cancel_pointer();
                                return Some(EventResult::handled());
                            }
                            return Some(EventResult::handled());
                        }
                        MouseEventKind::Up(MouseButton::Left) => {
                            let owner = self.pointer_owner.take()?;
                            if !self.pointer_owner_contains(owner, x, y) {
                                self.cancel_pointer();
                                return Some(EventResult::handled());
                            }
                            if let PointerOwner::Control(id) = owner
                                && self.pressed_target.take() != self.click_target(id, x, y)
                            {
                                self.cancel_pointer();
                                return Some(EventResult::handled());
                            }
                            let interaction = match owner {
                                PointerOwner::Control(id) => self.pointer_interaction(id, x, y),
                                PointerOwner::Dismiss => Some(Interaction::Cancel),
                            };
                            return Some(match interaction {
                                Some(action) => EventResult::with_action(action),
                                None => EventResult::handled(),
                            });
                        }
                        _ => return None,
                    }
                }
                if matches!(
                    mouse.kind,
                    MouseEventKind::ScrollUp | MouseEventKind::ScrollDown
                ) {
                    let target = self.hit(x, y).and_then(|hit| match hit {
                        PointerHit::Control(id) => {
                            self.control(id).and_then(|control| match control.kind {
                                ControlKind::ChoiceList { len, selected } if control.enabled => {
                                    Some((id, len, selected))
                                }
                                ControlKind::ComboBox {
                                    len,
                                    selected,
                                    expanded: true,
                                } if control.enabled => Some((id, len, selected)),
                                ControlKind::PathField {
                                    len,
                                    selected,
                                    expanded: true,
                                } if control.enabled => Some((id, len, selected)),
                                _ => None,
                            })
                        }
                        PointerHit::Dismiss => None,
                    });
                    let Some((id, len, selected)) = target else {
                        let (viewport, height) = self.viewport?;
                        if !self.viewport_active || !viewport.area().contains((x, y).into()) {
                            return None;
                        }
                        // ChoiceList wheel events move by one row too.
                        let offset = if mouse.kind == MouseEventKind::ScrollUp {
                            viewport.offset().saturating_sub(1)
                        } else {
                            viewport.offset().saturating_add(1)
                        };
                        self.viewport = Some((
                            super::FormViewport::new(viewport.area(), height, offset, None),
                            height,
                        ));
                        // Scrolling follows any focus repair in the last frame.
                        // Only a subsequent focus change should reveal again.
                        self.viewport_focus = self.pending_focus.or_else(|| self.focused());
                        self.viewport_reveal = false;
                        return Some(EventResult::handled());
                    };
                    let code = if mouse.kind == MouseEventKind::ScrollUp {
                        KeyCode::Up
                    } else {
                        KeyCode::Down
                    };
                    self.focus(id);
                    if let Some(next) =
                        self.list_selection(id, code, KeyModifiers::NONE, selected, len)
                    {
                        self.set_selected(id, next);
                        return Some(EventResult::with_action(Interaction::Select(id, next)));
                    }
                    return Some(EventResult::handled());
                }
                if let MouseEventKind::Down(MouseButton::Left) = mouse.kind {
                    let Some(hit) = self.hit(x, y) else {
                        self.cancel_pointer();
                        return None;
                    };
                    match hit {
                        PointerHit::Dismiss => {
                            if !self.dismiss_enabled {
                                return Some(EventResult::handled());
                            }
                            self.last_click = None;
                            self.pointer_owner = Some(PointerOwner::Dismiss);
                            return Some(EventResult::handled());
                        }
                        PointerHit::Control(id) => {
                            let control = self.control(id)?;
                            let (enabled, kind, cursor, editor) = (
                                control.enabled,
                                control.kind,
                                cursor_at(control, x, y),
                                control
                                    .editor_area
                                    .contains(ratatui::layout::Position::new(x, y)),
                            );
                            if !enabled {
                                self.cancel_pointer();
                                return Some(EventResult::handled());
                            }
                            // A press on another control closes an open
                            // completion popup. Focus follows the press, but
                            // the press itself only dismisses; the new control
                            // answers the next click.
                            if let Some(previous) =
                                self.focused().filter(|previous| *previous != id)
                                && matches!(
                                    self.kind(previous),
                                    ControlKind::PathField { expanded: true, .. }
                                )
                            {
                                self.cancel_pointer();
                                self.focus(id);
                                return Some(EventResult::with_action(Interaction::PathDismiss(
                                    previous,
                                )));
                            }
                            let control = self.control(id)?;
                            let in_popup = (kind.is_combo_box() || kind.is_path_field())
                                && control.popup_area.contains((x, y).into());
                            if in_popup {
                                let row = usize::from(y.saturating_sub(control.popup_area.y));
                                if control.popup_row_map.get(row).copied().flatten().is_none() {
                                    return Some(EventResult::handled());
                                }
                            }
                            if kind.is_choice_list() && !editor {
                                let row = usize::from(y.saturating_sub(control.area.y))
                                    + control.list_offset;
                                if !control.row_enabled.get(row).copied().unwrap_or(true)
                                    || (!control.row_map.is_empty()
                                        && control.row_map.get(row).copied().flatten().is_none())
                                {
                                    self.cancel_pointer();
                                    return Some(EventResult::handled());
                                }
                            }
                            let target = self.click_target(id, x, y);
                            if self
                                .last_click
                                .as_ref()
                                .is_some_and(|(last, _)| Some(last) != target.as_ref())
                            {
                                self.last_click = None;
                            }
                            self.focus(id);
                            // A press inside the popup is a row click, not a
                            // place-the-cursor click, so it arms the gesture
                            // before the field's editor claims it.
                            if in_popup && kind.is_path_field() {
                                self.pressed_target = target;
                                self.pointer_owner = Some(PointerOwner::Control(id));
                                return Some(EventResult::handled());
                            }
                            if kind.is_field() || editor {
                                return Some(EventResult::with_action(Interaction::Edit(
                                    id,
                                    FieldEdit::Cursor(cursor),
                                )));
                            }
                            if kind.is_button()
                                || kind.is_checkbox()
                                || kind.is_choice_list()
                                || kind.is_combo_box()
                                || kind.is_tab_strip()
                            {
                                self.pressed_target = target;
                                self.pointer_owner = Some(PointerOwner::Control(id));
                                return Some(EventResult::handled());
                            }
                        }
                    }
                }
                None
            }
            _ => None,
        }
    }

    fn pointer_owner_contains(&self, owner: PointerOwner<K>, x: u16, y: u16) -> bool {
        match owner {
            PointerOwner::Control(id) => self.control(id).is_some_and(|control| {
                control.active
                    && control.enabled
                    && (control.area.contains((x, y).into())
                        || control.popup_area.contains((x, y).into()))
            }),
            PointerOwner::Dismiss => {
                self.dismiss_is_eligible() && self.dismiss_area.contains((x, y).into())
            }
        }
    }

    fn click_target(&self, id: K, x: u16, y: u16) -> Option<ClickTarget<K>> {
        let control = self.active_control(id)?;
        let item = if control.kind.is_choice_list() {
            let row = usize::from(y.saturating_sub(control.area.y)) + control.list_offset;
            if !control.row_enabled.get(row).copied().unwrap_or(true) {
                return None;
            }
            Some(if control.row_map.is_empty() {
                row
            } else {
                control.row_map.get(row).copied().flatten()?
            })
        } else if control.kind.is_tab_strip() {
            control
                .region_map
                .iter()
                .find(|(start, end, _)| x >= *start && x < *end)
                .map(|(_, _, item)| *item)
        } else if control.popup_area.contains((x, y).into()) {
            control
                .popup_row_map
                .get(usize::from(y.saturating_sub(control.popup_area.y)))
                .copied()
                .flatten()
        } else {
            None
        };
        Some(ClickTarget {
            id,
            item,
            area: control.area,
            revision: control.revision,
        })
    }

    fn pointer_interaction(&mut self, id: K, x: u16, y: u16) -> Option<Interaction<K>> {
        let control = self.control(id)?;
        match control.kind {
            ControlKind::Button => Some(Interaction::Activate(id)),
            ControlKind::Checkbox => Some(Interaction::Toggle(id)),
            ControlKind::ChoiceList { len, .. } => {
                let row = usize::from(y.saturating_sub(control.area.y)) + control.list_offset;
                if (control.row_map.is_empty() && row >= len)
                    || !control.row_enabled.get(row).copied().unwrap_or(true)
                {
                    return None;
                }
                let selected = if control.row_map.is_empty() {
                    row
                } else {
                    control.row_map.get(row).copied().flatten()?
                };
                let target = self.click_target(id, x, y)?;
                let activate = control.activation == ListActivation::SingleClick
                    || self.last_click.as_ref().is_some_and(|(previous, at)| {
                        *previous == target
                            && self.event_time.saturating_duration_since(*at)
                                <= DOUBLE_CLICK_INTERVAL
                    });
                self.last_click = if activate {
                    None
                } else {
                    Some((target, self.event_time))
                };
                self.set_selected(id, selected);
                Some(if activate {
                    Interaction::Activate(id)
                } else {
                    Interaction::Select(id, selected)
                })
            }
            ControlKind::Tabs { len, .. } => {
                let index = control
                    .region_map
                    .iter()
                    .find(|(start, end, _)| x >= *start && x < *end)
                    .map(|(_, _, index)| *index)
                    .filter(|index| *index < len);
                index.map(|index| {
                    self.set_selected(id, index);
                    Interaction::Select(id, index)
                })
            }
            ControlKind::ComboBox { expanded, .. } => {
                if expanded && control.popup_area.contains((x, y).into()) {
                    let row = usize::from(y.saturating_sub(control.popup_area.y));
                    let index = control.popup_row_map.get(row).copied().flatten()?;
                    self.set_selected(id, index);
                    Some(Interaction::ComboBoxCommit(id, index))
                } else if expanded {
                    Some(Interaction::ComboBoxDismiss(id))
                } else {
                    Some(Interaction::Activate(id))
                }
            }
            ControlKind::PathField { expanded, .. } => {
                if expanded && control.popup_area.contains((x, y).into()) {
                    let row = usize::from(y.saturating_sub(control.popup_area.y));
                    let index = control.popup_row_map.get(row).copied().flatten()?;
                    self.set_selected(id, index);
                    Some(Interaction::PathCommit(id, index))
                } else {
                    // A click in the field itself keeps the cursor placement
                    // the press already emitted.
                    None
                }
            }
            ControlKind::TextField => None,
        }
    }
}

impl<K: Copy + Eq> Clone for Form<K> {
    fn clone(&self) -> Self {
        let focused = self.focused();
        let mut clone = Self::new();
        clone.order.clone_from(&self.order);
        clone.last_order.clone_from(&self.last_order);
        clone.pending_focus = focused.or(self.pending_focus);
        clone.dismiss_area = self.dismiss_area;
        clone.dismiss_enabled = self.dismiss_enabled;
        clone.dismiss_active = self.dismiss_active;
        clone.default_action = self.default_action;
        clone.blocked_activation = self.blocked_activation;
        clone.viewport = self.viewport;
        clone.viewport_focus = self.viewport_focus;
        clone.viewport_reveal = self.viewport_reveal;
        clone.viewport_active = self.viewport_active;
        // A physical pointer gesture belongs to the original view, never a draft copy.
        clone.pointer_owner = None;
        clone.controls = self
            .controls
            .iter()
            .map(|control| {
                let mut cloned = Control::new(control.id, control.kind);
                cloned.area = control.area;
                cloned.uses_vertical_keys = control.uses_vertical_keys;
                cloned.enabled = control.enabled;
                cloned.active = control.active;
                cloned.cursor_map.clone_from(&control.cursor_map);
                cloned
                    .multiline_cursor_map
                    .clone_from(&control.multiline_cursor_map);
                cloned.editor_area = control.editor_area;
                cloned.region_map.clone_from(&control.region_map);
                cloned.list_offset = control.list_offset;
                cloned.row_map.clone_from(&control.row_map);
                cloned.row_enabled.clone_from(&control.row_enabled);
                cloned.popup_area = control.popup_area;
                cloned.popup_row_map.clone_from(&control.popup_row_map);
                cloned.activation = control.activation;
                cloned.contents.clone_from(&control.contents);
                cloned.identity.clone_from(&control.identity);
                cloned.revision = control.revision;
                cloned
            })
            .collect();
        clone.rebuild_without_previous_focus();
        if let Some(id) = focused.filter(|id| clone.is_eligible(*id)) {
            clone.focus(id);
        }
        clone
    }
}

impl<K: Copy + Eq> PartialEq for Form<K> {
    fn eq(&self, other: &Self) -> bool {
        self.controls
            .iter()
            .filter(|control| control.active)
            .map(|control| (control.id, control.area, control.enabled, control.kind))
            .eq(other
                .controls
                .iter()
                .filter(|control| control.active)
                .map(|control| (control.id, control.area, control.enabled, control.kind)))
            && self.focused() == other.focused()
    }
}

impl<K: Copy + Eq> Eq for Form<K> {}

impl<K: Copy + Eq> fmt::Debug for Form<K> {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter
            .debug_struct("Form")
            .field("control_count", &self.controls.len())
            .field("active_count", &self.order.len())
            .field("has_focus", &self.focused().is_some())
            .field("captures_pointer", &self.captures_pointer())
            .finish()
    }
}

impl<K: Copy + Eq> Form<K> {
    fn rebuild_without_previous_focus(&mut self) {
        let old_focus = std::mem::take(&mut self.focus_tree);
        let mut builder = FocusBuilder::new(Some(old_focus));
        for id in &self.order {
            if let Some(control) = self.active_control(*id) {
                builder.leaf_widget(control);
            }
        }
        self.focus_tree = builder.build();
    }
}

fn is_tab(key: KeyEvent) -> bool {
    key.code == KeyCode::Tab || key.code == KeyCode::BackTab
}

fn is_back_tab(key: KeyEvent) -> bool {
    key.code == KeyCode::BackTab
        || (key.code == KeyCode::Tab && key.modifiers.contains(KeyModifiers::SHIFT))
}

/// How far `ctrl+d` and `ctrl+u` move a list, following the vim convention of
/// half a screen; the lists this serves are short, so the step is a constant.
const HALF_PAGE: usize = 8;

/// The keys every list answers: arrows, Home/End, the Page keys, and the vim
/// set (`j`, `k`, `G`, `ctrl+d`, `ctrl+u`). A focused text field never reaches
/// here, because fields answer with [`Interaction::Edit`] first, so the letters
/// stay text wherever text is being typed.
fn list_selection(
    code: KeyCode,
    modifiers: KeyModifiers,
    selected: usize,
    rows: usize,
) -> Option<usize> {
    if rows == 0 {
        return None;
    }
    let last = rows - 1;
    let ctrl = modifiers.contains(KeyModifiers::CONTROL);
    match code {
        KeyCode::Char('d') if ctrl => Some((selected + HALF_PAGE).min(last)),
        KeyCode::Char('u') if ctrl => Some(selected.saturating_sub(HALF_PAGE)),
        _ if ctrl => None,
        KeyCode::Up | KeyCode::Char('k') => Some(selected.saturating_sub(1)),
        KeyCode::Down | KeyCode::Char('j') => Some((selected + 1).min(last)),
        KeyCode::Home => Some(0),
        KeyCode::End | KeyCode::Char('G') => Some(last),
        KeyCode::PageUp => Some(selected.saturating_sub(5)),
        KeyCode::PageDown => Some((selected + 5).min(last)),
        _ => None,
    }
}

/// Whether a display row can be selected: it is enabled, it stands for an
/// item, and it is not another row of the item already selected.
fn row_selectable<K>(control: &Control<K>, row: usize, selected: usize) -> bool {
    control.row_enabled.get(row).copied().unwrap_or(true)
        && control.row_map[row].is_some()
        && control.row_map[row] != Some(selected)
}

/// Walks `times` selectable rows from `from`, stopping at the end of the list
/// and returning the last row reached.
fn step_rows<K>(
    control: &Control<K>,
    from: usize,
    selected: usize,
    forward: bool,
    times: usize,
) -> Option<usize> {
    let len = control.row_map.len();
    let mut current = from;
    let mut reached = None;
    for _ in 0..times {
        let next = if forward {
            ((current + 1)..len).find(|row| row_selectable(control, *row, selected))
        } else {
            (0..current)
                .rev()
                .find(|row| row_selectable(control, *row, selected))
        };
        match next {
            Some(row) => {
                current = row;
                reached = Some(row);
            }
            None => break,
        }
    }
    reached
}

fn page_target<K>(control: &Control<K>, current: usize, forward: bool) -> Option<usize> {
    let len = control.row_map.len();
    let area_rows = usize::from(control.area.height).max(1);
    let target = if forward {
        current.saturating_add(area_rows).min(len.saturating_sub(1))
    } else {
        current.saturating_sub(area_rows)
    };
    let mut range: Box<dyn Iterator<Item = usize>> = if forward {
        Box::new(target..len)
    } else {
        Box::new((0..=target).rev())
    };
    range.find(|row| {
        control.row_enabled.get(*row).copied().unwrap_or(true) && control.row_map[*row].is_some()
    })
}

fn tab_selection(code: KeyCode, selected: usize, tabs: usize) -> Option<usize> {
    if tabs == 0 {
        return None;
    }
    let last = tabs - 1;
    match code {
        KeyCode::Left => Some(selected.saturating_sub(1)),
        KeyCode::Right => Some((selected + 1).min(last)),
        KeyCode::Home => Some(0),
        KeyCode::End => Some(last),
        _ => None,
    }
}

fn cursor_at<K>(control: &Control<K>, x: u16, y: u16) -> usize {
    if !control.multiline_cursor_map.is_empty() {
        let row_distance = control
            .multiline_cursor_map
            .iter()
            .map(|(_, row, _)| row.abs_diff(y))
            .min()
            .unwrap_or(0);
        let column_distance = control
            .multiline_cursor_map
            .iter()
            .filter(|(_, row, _)| row.abs_diff(y) == row_distance)
            .map(|(column, _, _)| column.abs_diff(x))
            .min()
            .unwrap_or(0);
        return control
            .multiline_cursor_map
            .iter()
            .filter(|(column, row, _)| {
                row.abs_diff(y) == row_distance && column.abs_diff(x) == column_distance
            })
            .max_by_key(|(_, _, offset)| *offset)
            .map_or(0, |(_, _, offset)| *offset);
    }
    control
        .cursor_map
        .iter()
        .min_by_key(|(column, _)| column.abs_diff(x))
        .map_or(0, |(_, offset)| *offset)
}

/// Applies a field edit to the existing readline editor.
///
/// A cursor move counts as a change: callers such as the path fields recompute
/// completions from the text under the cursor.
pub fn apply_field_edit(input: &mut TextInput, edit: FieldEdit) -> EditOutcome {
    match edit {
        FieldEdit::Key(key) => {
            let cursor = input.cursor();
            let outcome = input.handle_key(key);
            if input.cursor() == cursor {
                outcome
            } else {
                EditOutcome::Changed
            }
        }
        FieldEdit::Paste(text) => {
            if input.insert_str(&crate::text_input::single_line_paste(&text)) {
                EditOutcome::Changed
            } else {
                EditOutcome::Handled
            }
        }
        FieldEdit::Cursor(offset) => {
            let before = input.cursor();
            input.set_cursor(offset);
            if before == input.cursor() {
                EditOutcome::Handled
            } else {
                EditOutcome::Changed
            }
        }
    }
}

#[cfg(test)]
mod tests;
