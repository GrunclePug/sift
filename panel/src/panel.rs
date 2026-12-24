//! What the panel knows and how it looks. Nothing here calls the viewer, so
//! the tests run natively.

use spatial_viewer_sdk::json::{self, serde::Deserialize, serde_json::Value};
use spatial_viewer_sdk::types::{NodeId, UiSurfaceStyle, UiTextRole, UiTone};
use spatial_viewer_sdk::{layout_box, UiBuilder};

/// The viewer names at most this many selected items.
const MAX_SELECTED: u32 = 64;

/// Seconds between status requests while sift is working, and while it is not.
const BUSY_REFRESH: f32 = 2.;
const IDLE_REFRESH: f32 = 10.;

const ROOT: NodeId = 1;
const COUNTS: NodeId = 2;
const WAITING: NodeId = 3;
const LIBRARY: NodeId = 4;
const DOWNLOADING: NodeId = 5;
const FAILED: NodeId = 6;
const REVIEW: NodeId = 10;
const REVIEW_TITLE: NodeId = 11;
const REVIEW_BUTTONS: NodeId = 12;
const APPROVE: NodeId = 13;
const REJECT: NodeId = 14;
const BUTTONS: NodeId = 20;
const PULL: NodeId = 21;
const OPEN: NodeId = 22;
const ERROR: NodeId = 30;
const MORE_JOBS: NodeId = 31;
const FIRST_JOB: NodeId = 40;

#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Command {
    Approve,
    Reject,
    PullAll,
    OpenWeb,
}

#[derive(Clone, Debug, Default, PartialEq, Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde")]
pub struct Status {
    waiting: u32,
    downloading: u32,
    failed: u32,
    library: u32,
    jobs: u32,
    job_lines: Vec<String>,
}

#[derive(Debug, PartialEq)]
pub struct Notice {
    pub text: String,
    pub is_error: bool,
}

#[derive(Clone, Debug, Default)]
pub struct Panel {
    status: Option<Status>,
    error: Option<String>,
    total_points: u32,
    selected: Vec<String>,
    selected_count: u32,
    /// Requests sift has not answered yet.
    status_request: Option<u64>,
    pull_request: Option<u64>,
    review: Option<u64>,
    since_status: f32,
    stale: bool,
}

/// The body of a reply from sift, or why there is none.
pub fn reply(status: u16, body: &str) -> Result<Value, String> {
    if status == 200 {
        return json::parse(body);
    }
    Err(json::parse::<crate::Failure>(body)
        .map_or_else(|_| format!("sift answered {status}"), |f| f.error))
}

impl Panel {
    pub fn selected(&self) -> &[String] {
        &self.selected
    }

    pub fn status_requested(&mut self, id: u64) {
        self.status_request = Some(id);
        self.since_status = 0.;
        self.stale = false;
    }

    pub fn status_failed(&mut self, error: String) {
        self.status_request = None;
        self.since_status = 0.;
        self.stale = false;
        self.error = Some(error);
    }

    /// Passes time and says whether to ask for the status again.
    pub fn tick(&mut self, seconds: f32) -> bool {
        self.since_status += seconds;
        let busy = self
            .status
            .as_ref()
            .is_some_and(|s| s.jobs + s.downloading > 0);
        let wait = if busy || self.error.is_some() {
            BUSY_REFRESH
        } else {
            IDLE_REFRESH
        };
        self.status_request.is_none() && (self.stale || self.since_status >= wait)
    }

    pub fn scene(&mut self, total: u32, selected_count: u32, selected: Vec<String>) {
        self.stale |= self.total_points != total;
        self.total_points = total;
        self.selected_count = selected_count;
        self.selected = selected;
    }

    fn can_review(&self) -> bool {
        self.review.is_none() && (1..=MAX_SELECTED).contains(&self.selected_count)
    }

    pub fn clicked(&self, node: NodeId) -> Option<Command> {
        match node {
            APPROVE if self.can_review() => Some(Command::Approve),
            REJECT if self.can_review() => Some(Command::Reject),
            PULL if self.pull_request.is_none() => Some(Command::PullAll),
            OPEN => Some(Command::OpenWeb),
            _ => None,
        }
    }

    pub fn command_sent(&mut self, command: Command, id: u64) {
        match command {
            Command::Approve | Command::Reject => self.review = Some(id),
            Command::PullAll => self.pull_request = Some(id),
            Command::OpenWeb => {}
        }
    }

    pub fn action_finished(&mut self, id: u64) {
        if self.review == Some(id) {
            self.review = None;
            self.stale = true;
        }
    }

    /// Takes in a reply and returns what to tell the user, if anything.
    pub fn http_result(&mut self, id: u64, result: Result<Value, String>) -> Option<Notice> {
        if self.status_request == Some(id) {
            self.status_request = None;
            match result.and_then(|v| json::serde_json::from_value(v).map_err(|e| e.to_string())) {
                Ok(status) => {
                    self.status = Some(status);
                    self.error = None;
                }
                Err(error) => self.error = Some(error),
            }
            return None;
        }
        if self.pull_request != Some(id) {
            return None;
        }
        self.pull_request = None;
        self.stale = true;
        let (text, is_error) = match result {
            Ok(value) => (
                value["message"].as_str().unwrap_or("done").to_owned(),
                false,
            ),
            Err(error) => (error, true),
        };
        Some(Notice {
            text: format!("sift: {text}"),
            is_error,
        })
    }

    pub fn looks_like(&self, other: &Self) -> bool {
        self.status == other.status
            && self.error == other.error
            && self.selected_count == other.selected_count
            && self.review.is_some() == other.review.is_some()
            && self.pull_request.is_some() == other.pull_request.is_some()
    }

    pub fn build(&self) -> UiBuilder {
        let mut ui = UiBuilder::new();
        ui.column(ROOT, None, layout_box(8., 6., false));
        if let Some(status) = &self.status {
            self.counts(&mut ui, status);
        }
        if let Some(error) = &self.error {
            ui.text(
                ERROR,
                Some(ROOT),
                error,
                UiTextRole::Body,
                UiTone::StatusError,
            );
        }
        self.review(&mut ui);
        ui.row(BUTTONS, Some(ROOT), layout_box(6., 0., true))
            .button(
                PULL,
                Some(BUTTONS),
                "Pull all",
                UiTone::Primary,
                self.pull_request.is_none(),
                false,
            )
            .button(
                OPEN,
                Some(BUTTONS),
                "Open sift",
                UiTone::Primary,
                true,
                false,
            );
        if let Some(status) = &self.status {
            jobs(&mut ui, status);
        }
        ui
    }

    fn counts(&self, ui: &mut UiBuilder, status: &Status) {
        ui.row(COUNTS, Some(ROOT), layout_box(12., 0., true));
        let mut stat = |id, label, value: u32, tone| {
            ui.stat(id, Some(COUNTS), label, value.to_string(), tone);
        };
        stat(WAITING, "To review", status.waiting, UiTone::Readout);
        stat(LIBRARY, "Library", status.library, UiTone::Readout);
        if status.downloading > 0 {
            stat(
                DOWNLOADING,
                "Downloading",
                status.downloading,
                UiTone::StatusInfo,
            );
        }
        if status.failed > 0 {
            stat(FAILED, "Failed", status.failed, UiTone::StatusWarning);
        }
    }

    fn review(&self, ui: &mut UiBuilder) {
        let title = match self.selected_count {
            0 => "Select items to approve or reject them.".to_owned(),
            1 => "1 item selected".to_owned(),
            n if n > MAX_SELECTED => {
                format!("{n} items selected. Select up to {MAX_SELECTED} to review them.")
            }
            n => format!("{n} items selected"),
        };
        ui.card(
            REVIEW,
            Some(ROOT),
            UiSurfaceStyle::Tray,
            layout_box(6., 7., false),
        )
        .text(
            REVIEW_TITLE,
            Some(REVIEW),
            title,
            UiTextRole::Body,
            UiTone::Secondary,
        )
        .row(REVIEW_BUTTONS, Some(REVIEW), layout_box(6., 0., true))
        .button(
            APPROVE,
            Some(REVIEW_BUTTONS),
            "Approve",
            UiTone::StatusOk,
            self.can_review(),
            false,
        )
        .button(
            REJECT,
            Some(REVIEW_BUTTONS),
            "Reject",
            UiTone::StatusError,
            self.can_review(),
            false,
        );
    }
}

fn jobs(ui: &mut UiBuilder, status: &Status) {
    for (line, id) in status.job_lines.iter().zip(FIRST_JOB..) {
        ui.text(id, Some(ROOT), line, UiTextRole::Body, UiTone::Secondary);
    }
    let more = status.jobs.saturating_sub(status.job_lines.len() as u32);
    if more > 0 {
        ui.text(
            MORE_JOBS,
            Some(ROOT),
            format!("and {more} more"),
            UiTextRole::Body,
            UiTone::Muted,
        );
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use spatial_viewer_sdk::json::serde_json::json;
    use spatial_viewer_sdk::ui::UiWidget;

    const STATUS: &str = r#"{"waiting":16,"downloading":0,"failed":0,"library":172,
        "duplicates":1,"jobs":0,"job_lines":[]}"#;

    fn loaded(body: &str) -> Panel {
        let mut panel = Panel::default();
        panel.status_requested(1);
        assert_eq!(panel.http_result(1, reply(200, body)), None);
        panel
    }

    /// Every text the panel shows, with "-" before disabled buttons.
    fn texts(panel: &Panel) -> Vec<String> {
        let ui = panel.build();
        let mut ids: Vec<_> = ui.nodes().iter().map(|n| n.id).collect();
        ids.sort_unstable();
        ids.dedup();
        assert_eq!(ids.len(), ui.nodes().len(), "node ids repeat");
        ui.nodes()
            .iter()
            .filter_map(|n| match &n.widget {
                UiWidget::Text(t) => Some(t.text.clone()),
                UiWidget::Stat(s) => Some(format!("{} {}", s.label, s.value)),
                UiWidget::Button(b) if b.enabled => Some(b.label.clone()),
                UiWidget::Button(b) => Some(format!("-{}", b.label)),
                _ => None,
            })
            .collect()
    }

    #[test]
    fn shows_counts_and_jobs() {
        assert_eq!(
            texts(&loaded(STATUS)),
            [
                "To review 16",
                "Library 172",
                "Select items to approve or reject them.",
                "-Approve",
                "-Reject",
                "Pull all",
                "Open sift",
            ]
        );
        let busy = loaded(
            r#"{"waiting":1,"downloading":2,"failed":3,"library":4,"duplicates":0,
            "jobs":5,"job_lines":["Pulling a","Pulling b","Pulling c"]}"#,
        );
        let shown = texts(&busy);
        assert_eq!(
            shown[..4],
            ["To review 1", "Library 4", "Downloading 2", "Failed 3"]
        );
        assert_eq!(
            shown[shown.len() - 4..],
            ["Pulling a", "Pulling b", "Pulling c", "and 2 more"]
        );
    }

    #[test]
    fn reviews_up_to_64_items_once() {
        let mut panel = loaded(STATUS);
        assert_eq!(panel.clicked(APPROVE), None);
        panel.scene(10, 2, vec!["pt:1".into(), "pt:2".into()]);
        assert!(texts(&panel).contains(&"2 items selected".to_owned()));
        assert_eq!(panel.clicked(APPROVE), Some(Command::Approve));
        assert_eq!(panel.clicked(REJECT), Some(Command::Reject));

        panel.command_sent(Command::Reject, 7);
        assert_eq!(panel.clicked(REJECT), None, "a second click repeats it");
        panel.action_finished(8);
        assert_eq!(panel.clicked(REJECT), None, "another action finished");
        panel.action_finished(7);
        assert_eq!(panel.clicked(REJECT), Some(Command::Reject));
        assert!(panel.tick(0.), "the counts changed");

        panel.scene(100, 65, vec![String::new(); 64]);
        assert_eq!(panel.clicked(APPROVE), None);
        assert!(texts(&panel).contains(&"-Approve".to_owned()));
    }

    #[test]
    fn asks_more_often_while_busy() {
        let mut panel = loaded(STATUS);
        assert!(!panel.tick(BUSY_REFRESH));
        assert!(panel.tick(IDLE_REFRESH));
        panel.status_requested(2);
        assert!(!panel.tick(IDLE_REFRESH), "a request is on its way");
        panel.http_result(2, reply(200, &STATUS.replace("\"jobs\":0", "\"jobs\":1")));
        panel.since_status = 0.;
        assert!(panel.tick(BUSY_REFRESH));

        let mut panel = loaded(STATUS);
        panel.scene(5, 0, vec![]);
        assert!(panel.tick(0.), "items came or went");
        panel.status_requested(3);
        panel.http_result(3, reply(200, STATUS));
        panel.scene(5, 0, vec![]);
        assert!(!panel.tick(0.));
    }

    #[test]
    fn reports_errors_and_recovers() {
        let mut panel = loaded(STATUS);
        panel.status_requested(2);
        let locked = r#"{"error":"another sift has this library open"}"#;
        assert_eq!(panel.http_result(2, reply(503, locked)), None);
        assert!(texts(&panel).contains(&"another sift has this library open".to_owned()));
        panel.status_requested(3);
        panel.http_result(3, reply(200, STATUS));
        assert!(!texts(&panel).contains(&"another sift has this library open".to_owned()));
        assert_eq!(reply(502, "gone"), Err("sift answered 502".to_owned()));
    }

    #[test]
    fn pulls_once_and_says_what_happened() {
        let mut panel = loaded(STATUS);
        assert_eq!(panel.clicked(PULL), Some(Command::PullAll));
        panel.command_sent(Command::PullAll, 5);
        assert_eq!(panel.clicked(PULL), None);
        let notice = panel.http_result(5, Ok(json!({"message": "Pulling from 3 source(s)"})));
        assert_eq!(
            notice,
            Some(Notice {
                text: "sift: Pulling from 3 source(s)".into(),
                is_error: false
            })
        );
        assert_eq!(panel.clicked(PULL), Some(Command::PullAll));
    }
}
