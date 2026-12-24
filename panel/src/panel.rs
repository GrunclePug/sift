//! What the panel knows and how it looks. sift describes the page to show, and
//! the panel keeps what was typed and clicked since. Nothing here calls the
//! viewer, so the tests run natively.

use std::collections::{BTreeMap, BTreeSet};

use spatial_viewer_sdk::json::serde::{Deserialize, Serialize};
use spatial_viewer_sdk::json::{self, serde_json};
use spatial_viewer_sdk::types::{NodeId, UiSurfaceStyle, UiTextRole, UiTone};
use spatial_viewer_sdk::{layout_box, UiBuilder};

const FIRST_PAGE: &str = "review";

/// The viewer names at most this many selected items.
const MAX_SELECTED: u32 = 64;

/// The viewer's limit for a text field.
const MAX_TYPED: u32 = 1024;

/// Seconds between refreshes while sift is working, while it is not, and after
/// something changed.
const BUSY_REFRESH: f32 = 2.;
const IDLE_REFRESH: f32 = 10.;
const CHANGED_REFRESH: f32 = 0.5;

/// A second click confirms from the first of these seconds, so that a
/// double-click does not, until the second. A new page takes no decisions
/// before the first either.
const CONFIRM_FROM: f32 = 0.5;

/// Seconds after which the items have moved for a new page.
const ARRANGED: f32 = 1.5;

/// The first tick after something includes at most this much time from before.
const TICK: f32 = 0.2;
const CONFIRM_UNTIL: f32 = 6.;

/// Seconds after which buttons show that sift is still busy with the last one.
const SLOW: f32 = 0.4;

const ROOT: NodeId = 1;

/// A page as sift describes it. `internal/plugin/panel.go` has the same types
/// and explains them.
#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde", default)]
struct View {
    page: String,
    form: String,
    widgets: Vec<Widget>,
    busy: bool,
    notice: String,
    failed: bool,
    saved: bool,
}

impl View {
    /// What the fields are about.
    fn form(&self) -> &str {
        if self.form.is_empty() {
            &self.page
        } else {
            &self.form
        }
    }

    /// The hidden values, which tell sift what the user saw.
    fn facts(&self) -> Vec<String> {
        let hidden = self.widgets.iter().filter(|w| w.kind == "hidden");
        hidden.map(|w| w.value.clone()).collect()
    }
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde", default)]
struct Widget {
    kind: String,
    text: String,
    tone: String,
    name: String,
    value: String,
    hint: String,
    options: Vec<Choice>,
    on: bool,
    open: String,
    #[serde(rename = "do")]
    work: String,
    action: String,
    confirm: String,
    items: Vec<Widget>,
    look: [f32; 4],
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde", default)]
struct Choice {
    value: String,
    text: String,
}

#[derive(Serialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde")]
struct Request<'a> {
    page: &'a str,
    #[serde(rename = "do")]
    work: &'a str,
    form: BTreeMap<&'a str, &'a str>,
}

/// What a click asks for.
#[derive(Clone, Debug, PartialEq)]
pub enum Command {
    /// Send this to sift.
    Ask(String),
    /// Run this action on the selected items.
    Act(String),
    /// Move the camera to see this far around a point.
    Look([f32; 3], f32),
}

#[derive(Debug, PartialEq)]
pub struct Notice {
    pub text: String,
    pub is_error: bool,
}

/// What the viewer shows next to the panel.
#[derive(Clone, Debug, Default)]
pub struct Scene {
    pub total: u32,
    /// The corners of the space that the items take up.
    pub bounds: Option<([f32; 3], [f32; 3])>,
    pub axes: Vec<String>,
    pub selected: Vec<String>,
    pub selected_count: u32,
}

#[derive(Clone, Debug, Default)]
pub struct Panel {
    view: Option<View>,
    error: Option<String>,
    /// What was typed or switched and not saved yet, by name.
    edits: BTreeMap<String, String>,
    /// Those that the last click sent to sift.
    sent: BTreeMap<String, String>,
    /// The button that waits for a second click, and for how long it has. That
    /// starts at the first tick, which includes time from before the click.
    armed: Option<(NodeId, Option<f32>)>,
    /// The last request to sift, until it is answered.
    request: Option<u64>,
    /// The last request came from a click, and others wait for its answer.
    working: bool,
    since_request: f32,
    /// Seconds since another page came up.
    since_moved: f32,
    /// The items have moved since then.
    arranged: bool,
    action: Option<u64>,
    /// The page to show once the action is done.
    next: String,
    stale: bool,
    scene: Scene,
}

/// The body of a reply from sift, or why there is none.
pub fn reply(status: u16, body: String) -> Result<String, String> {
    if status == 200 {
        return Ok(body);
    }
    Err(json::parse::<crate::Failure>(&body)
        .map_or_else(|_| format!("sift answered {status}"), |f| f.error))
}

impl Panel {
    pub fn selected(&self) -> &[String] {
        &self.scene.selected
    }

    /// Passes time and returns the request to send, if it is time for one.
    pub fn tick(&mut self, seconds: f32) -> Option<Command> {
        self.since_request += seconds;
        self.since_moved += seconds;
        if let Some((_, waited)) = &mut self.armed {
            let so_far = waited.map_or(0., |waited| waited + seconds);
            *waited = Some(so_far);
            if so_far > CONFIRM_UNTIL {
                self.armed = None;
            }
        }
        let busy = self.view.as_ref().is_some_and(|view| view.busy);
        let wait = if self.stale {
            CHANGED_REFRESH
        } else if busy || self.error.is_some() {
            BUSY_REFRESH
        } else {
            IDLE_REFRESH
        };
        (self.request.is_none() && self.since_request >= wait).then(|| self.refresh())
    }

    /// Asks for the page as it is now.
    pub fn refresh(&self) -> Command {
        self.ask(self.page(), "")
    }

    fn page(&self) -> &str {
        self.view.as_ref().map_or(FIRST_PAGE, |view| &view.page)
    }

    fn ask(&self, page: &str, work: &str) -> Command {
        let mut form = BTreeMap::new();
        if !work.is_empty() {
            for widget in self.view.iter().flat_map(|view| &view.widgets) {
                if !widget.name.is_empty() {
                    form.insert(widget.name.as_str(), self.value(widget));
                }
            }
        }
        let request = Request { page, work, form };
        Command::Ask(serde_json::to_string(&request).unwrap_or_default())
    }

    /// Notes that a request is on its way. A `click` makes others wait for it.
    pub fn asked(&mut self, id: u64, click: bool) {
        self.request = Some(id);
        self.working = click;
        if click {
            self.sent = self.edits.clone();
        }
        self.since_request = 0.;
        self.stale = false;
    }

    pub fn acted(&mut self, id: u64) {
        self.action = Some(id);
    }

    pub fn ask_failed(&mut self, error: String) {
        self.since_request = 0.;
        self.error = Some(error);
    }

    /// Returns the request for the page that follows the action, if any.
    pub fn action_finished(&mut self, id: u64, worked: bool) -> Option<Command> {
        if self.action != Some(id) {
            return None;
        }
        self.action = None;
        self.stale = true;
        let next = std::mem::take(&mut self.next);
        (worked && !next.is_empty() && !self.working).then(|| self.ask(&next, ""))
    }

    /// Takes in the answer to a request and returns what to tell the user, if
    /// anything.
    pub fn answered(&mut self, id: u64, result: Result<String, String>) -> Option<Notice> {
        if self.request != Some(id) {
            return None; // a click overtook it
        }
        self.request = None;
        let clicked = std::mem::take(&mut self.working);
        match result.and_then(|body| json::parse::<View>(&body)) {
            Ok(mut view) => {
                let asked = self.asks_about();
                if self.page() != view.page {
                    self.since_moved = -TICK;
                    self.arranged = false;
                    self.next.clear();
                }
                if self
                    .view
                    .as_ref()
                    .is_none_or(|old| old.form() != view.form())
                {
                    self.edits.clear();
                } else if view.saved {
                    let sent = &self.sent;
                    self.edits
                        .retain(|name, value| sent.get(name) != Some(value));
                }
                let notice = std::mem::take(&mut view.notice);
                let is_error = std::mem::take(&mut view.failed);
                view.saved = false;
                self.view = Some(view);
                // What a second click confirms is what the page said at the first.
                if self.asks_about() != asked {
                    self.armed = None;
                }
                self.error = None;
                (!notice.is_empty()).then_some(Notice {
                    text: notice,
                    is_error,
                })
            }
            Err(error) => {
                self.error = Some(error.clone());
                clicked.then_some(Notice {
                    text: error,
                    is_error: true,
                })
            }
        }
    }

    /// What the button that waits for a second click is about.
    fn asks_about(&self) -> Option<Vec<String>> {
        let button = self.find(self.armed?.0)?;
        let mut facts = self.view.as_ref()?.facts();
        facts.push(button.value);
        Some(facts)
    }

    pub fn scene(&mut self, scene: Scene) {
        let arranged = self.scene.bounds != scene.bounds;
        self.arranged |= arranged;
        self.stale |= arranged || self.scene.total != scene.total;
        self.scene = scene;
    }

    fn can_act(&self) -> bool {
        self.action.is_none() && (1..=MAX_SELECTED).contains(&self.scene.selected_count)
    }

    /// Whether the items stand where the page wants them. If they did not have
    /// to move, only time tells.
    fn can_look(&self) -> bool {
        self.scene.bounds.is_some() && (self.arranged || self.since_moved >= ARRANGED)
    }

    /// What clicking a button does. The first click on one that asks for a
    /// second only makes it ask.
    pub fn clicked(&mut self, node: NodeId) -> Option<Command> {
        let armed = self.armed.take();
        if self.working {
            return None;
        }
        let widget = self.find(node)?;
        if !widget.action.is_empty() && !self.can_act() {
            return None;
        }
        // The second half of a double-click is not meant for this page.
        if !widget.work.is_empty() && self.since_moved < CONFIRM_FROM {
            return None;
        }
        if !widget.confirm.is_empty() {
            match armed {
                Some((id, Some(waited))) if id == node && waited >= CONFIRM_FROM => {}
                Some((id, waited)) if id == node => {
                    self.armed = Some((id, waited));
                    return None;
                }
                _ => {
                    self.armed = Some((node, None));
                    return None;
                }
            }
        }
        if widget.kind == "look" {
            if !self.can_look() {
                return None;
            }
            let [x, down, z, radius] = widget.look;
            let (_, [_, top, _]) = self.scene.bounds?;
            return Some(Command::Look([x, top - down, z], radius));
        }
        if !widget.action.is_empty() {
            self.next = widget.open;
            Some(Command::Act(widget.action))
        } else if !widget.open.is_empty() {
            Some(self.ask(&widget.open, ""))
        } else {
            Some(self.ask(self.page(), &widget.work))
        }
    }

    pub fn toggled(&mut self, node: NodeId, on: bool) {
        if let Some(widget) = self.find(node) {
            let value = if on { "1" } else { "" };
            self.edits.insert(widget.name, value.to_owned());
        }
    }

    pub fn chose(&mut self, node: NodeId, index: u32) {
        if let Some(mut widget) = self.find(node) {
            if (index as usize) < widget.options.len() {
                let choice = widget.options.swap_remove(index as usize);
                self.edits.insert(widget.name, choice.value);
            }
        }
    }

    pub fn typed(&mut self, node: NodeId, text: String) {
        if let Some(widget) = self.find(node) {
            self.edits.insert(widget.name, text);
        }
    }

    /// What the Enter key does in a field.
    pub fn entered(&mut self, node: NodeId, text: String) -> Option<Command> {
        let widget = self.find(node)?;
        self.edits.insert(widget.name, text);
        if self.working || widget.work.is_empty() {
            return None;
        }
        Some(self.ask(self.page(), &widget.work))
    }

    /// The value of a field, toggle or select as shown.
    fn value<'a>(&'a self, widget: &'a Widget) -> &'a str {
        match self.edits.get(&widget.name) {
            Some(value) => value,
            None if widget.kind == "toggle" && widget.on => "1",
            None => &widget.value,
        }
    }

    fn find(&self, node: NodeId) -> Option<Widget> {
        let (_, shown) = self.build();
        shown.get(&node).map(|widget| (*widget).clone())
    }

    fn slow(&self) -> bool {
        self.working && self.since_request > SLOW
    }

    pub fn looks_like(&self, other: &Self) -> bool {
        self.view == other.view
            && self.error == other.error
            && self.edits == other.edits
            && self.armed.map(|(id, _)| id) == other.armed.map(|(id, _)| id)
            && self.slow() == other.slow()
            && self.scene.selected_count == other.scene.selected_count
            && self.scene.axes == other.scene.axes
            && self.can_look() == other.can_look()
            && self.action.is_some() == other.action.is_some()
    }

    pub fn ui(&self) -> UiBuilder {
        self.build().0
    }

    /// Draws the page. The map has the widgets that take input.
    fn build(&self) -> (UiBuilder, BTreeMap<NodeId, &Widget>) {
        let mut page = Page {
            panel: self,
            ui: UiBuilder::new(),
            ids: BTreeSet::from([0, ROOT]),
            shown: BTreeMap::new(),
        };
        page.ui.column(ROOT, None, layout_box(6., 2., false));
        if let Some(error) = &self.error {
            let id = page.id(ROOT, "error");
            page.ui
                .text(id, Some(ROOT), error, UiTextRole::Body, UiTone::StatusError);
        }
        for widget in self.view.iter().flat_map(|view| &view.widgets) {
            page.add(ROOT, widget);
        }
        (page.ui, page.shown)
    }
}

struct Page<'a> {
    panel: &'a Panel,
    ui: UiBuilder,
    ids: BTreeSet<NodeId>,
    shown: BTreeMap<NodeId, &'a Widget>,
}

impl<'a> Page<'a> {
    /// An ID that stays with a widget while others come and go, so that the
    /// viewer keeps the text cursor where it is.
    fn id(&mut self, parent: NodeId, key: &str) -> NodeId {
        let page = self.panel.page();
        let mut id = parent;
        for byte in page.bytes().chain([0]).chain(key.bytes()) {
            id = (id ^ NodeId::from(byte)).wrapping_mul(0x0100_0193); // FNV-1a
        }
        while !self.ids.insert(id) {
            id = id.wrapping_add(1);
        }
        id
    }

    fn add(&mut self, parent: NodeId, widget: &'a Widget) {
        let key = [
            &widget.kind,
            &widget.name,
            &widget.open,
            &widget.work,
            &widget.action,
        ]
        .map(String::as_str)
        .join("\0");
        let id = self.id(parent, &key);
        let within = Some(parent);
        let text = &widget.text;
        let tone = match widget.tone.as_str() {
            "error" => Some(UiTone::StatusError),
            "warning" => Some(UiTone::StatusWarning),
            "info" => Some(UiTone::StatusInfo),
            _ => None,
        };
        match widget.kind.as_str() {
            "title" => {
                self.ui
                    .text(id, within, text, UiTextRole::Title, UiTone::Primary);
            }
            "text" => {
                let tone = tone.unwrap_or(UiTone::Secondary);
                self.ui.text(id, within, text, UiTextRole::Body, tone);
            }
            "stat" => {
                let tone = tone.unwrap_or(UiTone::Readout);
                self.ui.stat(id, within, text, &widget.value, tone);
            }
            "divider" => {
                self.ui.divider(id, within);
            }
            "row" => {
                self.ui.row(id, within, layout_box(6., 0., true));
                self.add_all(id, &widget.items);
            }
            "selection" => {
                let count = self.panel.scene.selected_count;
                let about = match count {
                    0 => text.clone(),
                    1 => "1 item selected".to_owned(),
                    n if n > MAX_SELECTED => {
                        format!("{n} items selected. Select up to {MAX_SELECTED}.")
                    }
                    n => format!("{n} items selected"),
                };
                self.ui
                    .card(id, within, UiSurfaceStyle::Tray, layout_box(6., 7., false));
                let line = self.id(id, "about");
                self.ui
                    .text(line, Some(id), about, UiTextRole::Body, UiTone::Secondary);
                let buttons = self.id(id, "buttons");
                self.ui.row(buttons, Some(id), layout_box(6., 0., true));
                self.add_all(buttons, &widget.items);
            }
            "button" => self.button(id, within, widget),
            // Only the layout that names its axis like this has that place.
            "look" if self.panel.scene.axes.contains(&widget.value) => {
                self.button(id, within, widget);
            }
            "look" => {
                self.ui.text(
                    id,
                    within,
                    &widget.hint,
                    UiTextRole::Body,
                    UiTone::Secondary,
                );
            }
            "toggle" => {
                self.shown.insert(id, widget);
                let on = !self.panel.value(widget).is_empty();
                self.ui.toggle(id, within, text, on, true);
            }
            "select" => {
                self.shown.insert(id, widget);
                let value = self.panel.value(widget);
                let at = widget.options.iter().position(|o| o.value == value);
                let options = widget.options.iter().map(|o| o.text.clone()).collect();
                self.ui
                    .select(id, within, text, options, at.unwrap_or(0) as u32, true);
            }
            "field" => {
                self.shown.insert(id, widget);
                let label = self.id(id, "label");
                self.ui
                    .text(label, within, text, UiTextRole::Label, UiTone::Secondary);
                let value = self.panel.value(widget);
                self.ui
                    .text_input(id, within, &widget.hint, value, MAX_TYPED, true);
            }
            // From a newer sift than this panel.
            _ => {}
        }
    }

    fn add_all(&mut self, parent: NodeId, widgets: &'a [Widget]) {
        for widget in widgets {
            self.add(parent, widget);
        }
    }

    fn button(&mut self, id: NodeId, within: Option<NodeId>, widget: &'a Widget) {
        self.shown.insert(id, widget);
        let armed = self.panel.armed.is_some_and(|(armed, _)| armed == id);
        let label = if armed { &widget.confirm } else { &widget.text };
        let enabled = !self.panel.slow()
            && (widget.action.is_empty() || self.panel.can_act())
            && (widget.kind != "look" || self.panel.can_look());
        self.ui.button(
            id,
            within,
            label,
            UiTone::Primary,
            enabled,
            armed || widget.on,
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use spatial_viewer_sdk::json::serde_json::{json, Value};
    use spatial_viewer_sdk::ui::UiWidget;

    /// Has the panel ask for something and answers that with `view`.
    fn answer(panel: &mut Panel, click: bool, view: &Value) -> Option<Notice> {
        panel.asked(7, click);
        panel.answered(7, reply(200, view.to_string()))
    }

    fn showing(page: &str, widgets: Value) -> Panel {
        let mut panel = Panel::default();
        let view = json!({"page": page, "widgets": widgets});
        assert_eq!(answer(&mut panel, false, &view), None);
        panel.since_moved = CONFIRM_FROM;
        panel
    }

    /// Everything on the panel, with "-" before disabled buttons and "*" around
    /// active ones.
    fn texts(panel: &Panel) -> Vec<String> {
        panel
            .ui()
            .nodes()
            .iter()
            .filter_map(|n| match &n.widget {
                UiWidget::Text(t) => Some(t.text.clone()),
                UiWidget::Stat(s) => Some(format!("{} {}", s.label, s.value)),
                UiWidget::Button(b) if !b.enabled => Some(format!("-{}", b.label)),
                UiWidget::Button(b) if b.active => Some(format!("*{}*", b.label)),
                UiWidget::Button(b) => Some(b.label.clone()),
                UiWidget::Toggle(t) => Some(format!("{} {}", t.label, t.checked)),
                UiWidget::Select(s) => Some(s.options[s.selected as usize].clone()),
                UiWidget::TextInput(t) => Some(format!("[{}|{}]", t.value, t.placeholder)),
                _ => None,
            })
            .collect()
    }

    /// The ID of the widget with this name or button text.
    fn node(panel: &Panel, name: &str) -> NodeId {
        let (_, shown) = panel.build();
        let found = shown.iter().find(|(_, w)| w.name == name || w.text == name);
        *found.unwrap_or_else(|| panic!("no {name}")).0
    }

    fn selection(count: u32) -> Scene {
        Scene {
            total: 100,
            selected: vec![String::new(); count.min(MAX_SELECTED) as usize],
            selected_count: count,
            ..Scene::default()
        }
    }

    fn click(panel: &mut Panel, name: &str) -> Option<Value> {
        match panel.clicked(node(panel, name))? {
            Command::Ask(body) => Some(json::parse(&body).unwrap()),
            Command::Act(action) => Some(action.into()),
            Command::Look(at, radius) => Some(json!([at, radius])),
        }
    }

    #[test]
    fn draws_every_kind_of_widget() {
        let panel = showing(
            "creators",
            json!([
                {"kind": "row", "items": [
                    {"kind": "button", "text": "Review", "open": "review"},
                    {"kind": "button", "text": "Creators", "open": "creators", "on": true},
                ]},
                {"kind": "title", "text": "Alice"},
                {"kind": "stat", "text": "Library", "value": "172"},
                {"kind": "text", "text": "login required", "tone": "error"},
                {"kind": "divider"},
                {"kind": "toggle", "name": "videos", "text": "Videos", "on": true},
                {"kind": "select", "name": "site", "text": "Site", "value": "b",
                    "options": [{"value": "a", "text": "A"}, {"value": "b", "text": "B"}]},
                {"kind": "field", "name": "notes", "text": "Notes", "value": "hi", "hint": "None"},
                {"kind": "hologram", "text": "from the future"},
            ]),
        );
        assert_eq!(
            texts(&panel),
            [
                "Review",
                "*Creators*",
                "Alice",
                "Library 172",
                "login required",
                "Videos true",
                "B",
                "Notes",
                "[hi|None]",
            ]
        );
    }

    #[test]
    fn sends_the_form_and_keeps_it_until_saved() {
        let widgets = json!([
            {"kind": "field", "name": "link", "text": "Link", "do": "pull-link"},
            {"kind": "toggle", "name": "stage", "text": "Stage", "on": true},
            {"kind": "toggle", "name": "on", "text": "On"},
            {"kind": "select", "name": "site", "text": "Site", "value": "",
                "options": [{"value": "", "text": "Any"}, {"value": "x", "text": "X"}]},
            {"kind": "button", "text": "Save", "do": "pull-link"},
        ]);
        let mut panel = showing("review", widgets.clone());
        let link = node(&panel, "link");
        panel.typed(link, "https://example.test".into());
        panel.toggled(node(&panel, "stage"), false);
        panel.toggled(node(&panel, "on"), true);
        panel.chose(node(&panel, "site"), 1);
        panel.chose(node(&panel, "site"), 9);

        // A refresh that adds a line leaves the form and the field's ID alone.
        let mut more = widgets.clone();
        let line = json!({"kind": "text", "text": "Pulling"});
        more.as_array_mut().unwrap().insert(0, line);
        answer(
            &mut panel,
            false,
            &json!({"page": "review", "widgets": more}),
        );
        assert_eq!(node(&panel, "link"), link);

        let form = json!({"link": "https://example.test", "stage": "", "on": "1", "site": "x"});
        let request = json!({"page": "review", "do": "pull-link", "form": form});
        assert_eq!(click(&mut panel, "Save"), Some(request.clone()));
        let refused = json!({"page": "review", "widgets": widgets, "notice": "no", "failed": true});
        let notice = answer(&mut panel, true, &refused).unwrap();
        assert!(notice.is_error && notice.text == "no");

        let entered = panel.entered(link, "https://example.test".into());
        let Some(Command::Ask(body)) = entered else {
            panic!("Enter does nothing")
        };
        assert_eq!(json::parse::<Value>(&body).unwrap(), request);
        let saved = json!({"page": "review", "widgets": widgets, "saved": true});
        answer(&mut panel, true, &saved);
        assert!(panel.edits.is_empty());

        // What was typed while sift saved is not saved yet.
        panel.typed(link, "https://example.test/1".into());
        panel.toggled(node(&panel, "stage"), false);
        assert!(click(&mut panel, "Save").is_some());
        panel.asked(8, true);
        panel.typed(link, "https://example.test/2".into());
        panel.answered(8, reply(200, saved.to_string()));
        assert_eq!(panel.edits.len(), 1);
        assert_eq!(panel.edits["link"], "https://example.test/2");
        answer(
            &mut panel,
            true,
            &json!({"page": "creators", "widgets": []}),
        );
        assert!(panel.edits.is_empty());
    }

    #[test]
    fn keeps_the_form_on_the_way_to_its_other_pages() {
        let view = |page: &str, form: &str| {
            let remember =
                json!({"kind": "toggle", "name": "remember", "text": "Remember", "on": true});
            json!({"page": page, "form": form, "widgets": [remember]})
        };
        let mut panel = Panel::default();
        answer(&mut panel, true, &view("items", "items 1"));
        panel.toggled(node(&panel, "remember"), false);
        answer(&mut panel, true, &view("items/1", "items 1"));
        assert_eq!(texts(&panel), ["Remember false"]);
        answer(&mut panel, true, &view("items/1", "items 2"));
        assert_eq!(texts(&panel), ["Remember true"]);
    }

    #[test]
    fn asks_for_a_second_click() {
        let button = json!([
            {"kind": "button", "text": "Delete", "do": "delete/3", "confirm": "Delete all?"},
            {"kind": "button", "text": "Pull", "do": "pull/3"},
        ]);
        let mut panel = showing("edit/3", button);
        assert_eq!(click(&mut panel, "Delete"), None);
        assert_eq!(texts(&panel), ["*Delete all?*", "Pull"]);
        assert_eq!(click(&mut panel, "Delete"), None, "a double-click confirms");
        panel.tick(CONFIRM_FROM);
        let early = click(&mut panel, "Delete");
        assert_eq!(early, None, "time from before the first click counts");
        panel.tick(CONFIRM_FROM);
        assert_eq!(click(&mut panel, "Delete").unwrap()["do"], "delete/3");

        assert_eq!(click(&mut panel, "Delete"), None);
        panel.tick(0.2);
        panel.tick(CONFIRM_UNTIL + 1.);
        assert_eq!(texts(&panel), ["Delete", "Pull"], "it asks forever");
        assert_eq!(click(&mut panel, "Delete"), None);
        panel.tick(CONFIRM_FROM);
        assert!(click(&mut panel, "Pull").is_some());
        assert_eq!(
            click(&mut panel, "Delete"),
            None,
            "another button confirms it"
        );
    }

    #[test]
    fn asks_again_when_the_pair_changed() {
        let page = |seen: &str| {
            json!({"page": "duplicates/1", "widgets": [
                {"kind": "hidden", "name": "seen", "value": seen},
                {"kind": "button", "text": "Keep left", "do": "keep_left/1", "confirm": "Delete right?"},
            ]})
        };
        let mut panel = Panel::default();
        answer(&mut panel, false, &page("pending"));
        assert_eq!(click(&mut panel, "Keep left"), None);
        assert_eq!(texts(&panel), ["Keep left"], "a double-click decides");
        panel.tick(CONFIRM_FROM);
        assert_eq!(click(&mut panel, "Keep left"), None);
        assert_eq!(texts(&panel), ["Keep left"], "time from before counts");
        panel.tick(TICK);
        for (seen, armed) in [("pending", true), ("approved", false)] {
            assert_eq!(click(&mut panel, "Keep left"), None);
            answer(&mut panel, false, &page(seen));
            assert_eq!(texts(&panel) == ["*Delete right?*"], armed, "{seen}");
        }
    }

    #[test]
    fn asks_again_only_about_what_the_button_is_for() {
        let page = |shorts: &str, images: &str| {
            json!({"page": "kinds", "widgets": [
                {"kind": "button", "text": "Shorts", "do": "approve/short", "name": "short", "value": shorts, "confirm": "Sure?"},
                {"kind": "button", "text": "Images", "do": "approve/image", "name": "image", "value": images, "confirm": "Sure?"},
            ]})
        };
        let mut panel = Panel::default();
        answer(&mut panel, false, &page("1 2", "3"));
        panel.since_moved = CONFIRM_FROM;
        for (shorts, images, first) in [("1 2", "3 4", "*Sure?*"), ("1 2 5", "3 4", "Shorts")] {
            panel.armed = None;
            assert_eq!(click(&mut panel, "Shorts"), None);
            answer(&mut panel, false, &page(shorts, images));
            assert_eq!(texts(&panel), [first, "Images"]);
        }
        click(&mut panel, "Shorts");
        panel.tick(0.);
        panel.tick(CONFIRM_FROM);
        let form = json!({"short": "1 2 5", "image": "3 4"});
        assert_eq!(
            click(&mut panel, "Shorts"),
            Some(json!({"page": "kinds", "do": "approve/short", "form": form}))
        );
    }

    #[test]
    fn waits_for_the_answer_to_a_click() {
        let button = json!([{"kind": "button", "text": "Pull", "do": "pull"}]);
        let mut panel = showing("review", button);
        assert!(click(&mut panel, "Pull").is_some());
        panel.asked(2, true);
        assert_eq!(click(&mut panel, "Pull"), None);
        assert_eq!(texts(&panel), ["Pull"]);
        panel.tick(SLOW * 2.);
        assert_eq!(texts(&panel), ["-Pull"]);
        assert_eq!(panel.answered(1, Err("late".into())), None);
        assert_eq!(texts(&panel), ["-Pull"], "an older answer ends the wait");
        let notice = panel.answered(2, Err("gone".into())).unwrap();
        assert!(notice.is_error);
        assert_eq!(texts(&panel), ["gone", "Pull"]);
    }

    #[test]
    fn acts_on_up_to_64_items_once() {
        let mut panel = showing(
            "review",
            json!([{"kind": "selection", "text": "Select items.", "items": [
                {"kind": "button", "text": "Approve", "action": "approve_selected"},
            ]}]),
        );
        assert_eq!(texts(&panel), ["Select items.", "-Approve"]);
        assert_eq!(click(&mut panel, "Approve"), None);
        panel.scene(selection(2));
        assert_eq!(texts(&panel), ["2 items selected", "Approve"]);
        assert_eq!(
            click(&mut panel, "Approve"),
            Some("approve_selected".into())
        );
        panel.acted(7);
        assert_eq!(click(&mut panel, "Approve"), None, "it runs twice");
        panel.action_finished(8, true);
        assert_eq!(click(&mut panel, "Approve"), None, "another one finished");
        assert_eq!(panel.action_finished(7, true), None);
        assert!(click(&mut panel, "Approve").is_some());
        panel.scene(selection(65));
        assert_eq!(click(&mut panel, "Approve"), None);
    }

    #[test]
    fn opens_a_page_after_an_action_that_worked() {
        let mut panel = showing(
            "library",
            json!([{"kind": "selection", "text": "Select items.", "items": [
                {"kind": "button", "text": "Edit", "action": "edit_selected", "open": "items"},
            ]}]),
        );
        panel.scene(selection(2));
        for (worked, click_waits, opens) in [
            (true, false, true),
            (false, false, false),
            (true, true, false),
        ] {
            let edit = click(&mut panel, "Edit");
            assert_eq!(edit, Some("edit_selected".into()));
            panel.acted(7);
            panel.working = click_waits;
            match panel.action_finished(7, worked) {
                Some(Command::Ask(body)) if opens => {
                    let request: Value = json::parse(&body).unwrap();
                    assert_eq!(request, json!({"page": "items", "do": "", "form": {}}));
                }
                next => assert!(next.is_none() && !opens, "{next:?}"),
            }
        }
        panel.working = false;
        click(&mut panel, "Edit");
        panel.acted(7);
        answer(&mut panel, true, &json!({"page": "jobs", "widgets": []}));
        let next = panel.action_finished(7, true);
        assert_eq!(next, None, "it takes the user off the page they went to");
    }

    #[test]
    fn leads_to_a_place_in_the_scene() {
        let mut panel = showing(
            "duplicates",
            json!([{"kind": "look", "text": "Go to them", "value": "To decide",
                "hint": "Choose the layout.", "look": [1.5, 0.5, 0., 2.]}]),
        );
        assert_eq!(texts(&panel), ["Choose the layout."]);
        panel.scene(Scene {
            axes: vec!["To decide".into()],
            bounds: Some(([0.; 3], [4.; 3])),
            ..Scene::default()
        });
        assert_eq!(texts(&panel), ["Go to them"]);
        panel.arranged = false;
        assert_eq!(texts(&panel), ["-Go to them"], "it leads to the old place");
        assert_eq!(click(&mut panel, "Go to them"), None);
        panel.tick(ARRANGED);
        assert_eq!(
            click(&mut panel, "Go to them"),
            Some(json!([[1.5, 3.5, 0.], 2.]))
        );
        assert!(panel.tick(CHANGED_REFRESH).is_some(), "items moved");
    }

    #[test]
    fn refreshes_more_often_while_busy() {
        let quiet = json!({"page": "review", "widgets": []});
        let mut panel = Panel::default();
        answer(&mut panel, false, &quiet);
        assert_eq!(panel.tick(BUSY_REFRESH), None);
        assert_eq!(panel.tick(IDLE_REFRESH), Some(panel.refresh()));
        panel.asked(3, false);
        assert_eq!(panel.tick(IDLE_REFRESH), None, "a request is on its way");
        panel.answered(
            3,
            Ok(json!({"page": "review", "widgets": [], "busy": true}).to_string()),
        );
        panel.since_request = 0.;
        assert!(panel.tick(BUSY_REFRESH).is_some());

        answer(&mut panel, false, &quiet);
        panel.scene(Scene {
            total: 5,
            ..Scene::default()
        });
        assert!(panel.tick(CHANGED_REFRESH).is_some(), "items came or went");
        answer(&mut panel, false, &quiet);
        panel.scene(Scene {
            total: 5,
            ..Scene::default()
        });
        assert_eq!(panel.tick(CHANGED_REFRESH), None);
    }

    #[test]
    fn reports_errors_and_recovers() {
        let mut panel = Panel::default();
        panel.asked(1, false);
        let locked = r#"{"error":"another sift has this library open"}"#;
        assert_eq!(panel.answered(1, reply(503, locked.into())), None);
        assert_eq!(texts(&panel), ["another sift has this library open"]);
        assert!(panel.tick(BUSY_REFRESH).is_some());
        answer(
            &mut panel,
            false,
            &json!({"page": "review", "widgets": [{"kind": "text", "text": "fine"}]}),
        );
        assert_eq!(texts(&panel), ["fine"]);
        assert_eq!(
            reply(502, "gone".into()),
            Err("sift answered 502".to_owned())
        );
    }
}
