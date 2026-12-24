//! sift's panel in Mixed-Media-Spatial-Renderer: how much waits for review,
//! what is running, and buttons to review the selection and start pulls.

mod panel;

use std::collections::BTreeSet;

use spatial_viewer_sdk::types::{HttpMethod, InitInfo, LogLevel, NodeId, PanelAnchor, ViewerEvent};
use spatial_viewer_sdk::{export_viewer_plugin, host, json, ui, PanelSpecBuilder, ViewerPlugin};

use panel::{Command, Panel};

#[derive(Default)]
struct SiftPlugin {
    panel: Panel,
    /// What the viewer shows now, so unchanged panels are not sent again.
    shown: Option<Panel>,
    nodes: BTreeSet<NodeId>,
}

impl SiftPlugin {
    fn request_status(&mut self) {
        match host::request_plugin_http(HttpMethod::Get, "/sift/status", None) {
            Ok(id) => self.panel.status_requested(id),
            Err(error) => self.panel.status_failed(error),
        }
    }

    fn run(&mut self, command: Command) {
        let sent = match command {
            Command::Approve | Command::Reject => {
                let action = if command == Command::Approve {
                    "approve_selected"
                } else {
                    "reject_selected"
                };
                host::dispatch_action(action, self.panel.selected(), None)
            }
            Command::OpenWeb => host::dispatch_action("open_web", &[], None),
            Command::PullAll => {
                host::request_plugin_http(HttpMethod::Post, "/sift/pull", Some("{}"))
            }
        };
        match sent {
            Ok(id) => self.panel.command_sent(command, id),
            Err(error) => host::toast(&format!("sift: {error}"), true),
        }
    }

    fn show(&mut self) -> Result<(), String> {
        if self
            .shown
            .as_ref()
            .is_some_and(|old| old.looks_like(&self.panel))
        {
            return Ok(());
        }
        self.panel.build().sync_to_host(&mut self.nodes)?;
        self.shown = Some(self.panel.clone());
        Ok(())
    }
}

impl ViewerPlugin for SiftPlugin {
    fn init(&mut self, _: InitInfo) -> Result<(), String> {
        ui::set_panel(
            &PanelSpecBuilder::new("Library", PanelAnchor::RightColumn)
                .width_px(286.)
                .max_height_px(360.)
                .build(),
        )?;
        self.request_status();
        self.show()
    }

    fn on_event(&mut self, event: ViewerEvent) {
        match event {
            ViewerEvent::FrameTick(seconds) => {
                if self.panel.tick(seconds) {
                    self.request_status();
                }
            }
            ViewerEvent::SceneChanged(scene) => {
                let selected = scene
                    .selected_points
                    .into_iter()
                    .map(|p| p.point_key)
                    .collect();
                self.panel
                    .scene(scene.total_points, scene.selected_count, selected);
            }
            ViewerEvent::UiClick(node) => {
                if let Some(command) = self.panel.clicked(node) {
                    self.run(command);
                }
            }
            ViewerEvent::BackendHttpResult((id, result)) => {
                let result = result.and_then(|(status, body)| panel::reply(status, &body));
                if let Some(notice) = self.panel.http_result(id, result) {
                    host::toast(&notice.text, notice.is_error);
                }
            }
            // The viewer shows what a finished action reports, but not why one
            // failed.
            ViewerEvent::BackendActionResult((id, result)) => {
                self.panel.action_finished(id);
                if let Err(error) = result {
                    host::toast(&format!("sift: {error}"), true);
                }
            }
            _ => {}
        }
        if let Err(error) = self.show() {
            host::log(LogLevel::Warn, &error);
        }
    }
}

export_viewer_plugin!(SiftPlugin);

/// The error sift sends when a route fails.
#[derive(json::serde::Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde")]
struct Failure {
    error: String,
}
