//! sift's panel in Mixed-Media-Spatial-Renderer. sift decides what is on it;
//! this draws that and passes on what the user clicks and types.

mod panel;

use std::collections::BTreeSet;

use spatial_viewer_sdk::types::{
    HttpMethod, InitInfo, LogLevel, NodeId, PanelAnchor, Vec3, ViewerEvent,
};
use spatial_viewer_sdk::{export_viewer_plugin, host, json, ui, PanelSpecBuilder, ViewerPlugin};

use panel::{Command, Panel, Scene};

#[derive(Default)]
struct SiftPlugin {
    panel: Panel,
    /// What the viewer shows now, so unchanged panels are not sent again.
    shown: Option<Panel>,
    nodes: BTreeSet<NodeId>,
}

impl SiftPlugin {
    fn refresh(&mut self) {
        let command = self.panel.refresh();
        self.run(command, false);
    }

    fn run(&mut self, command: Command, click: bool) {
        match command {
            Command::Ask(body) => {
                match host::request_plugin_http(HttpMethod::Post, "/sift/panel", Some(&body)) {
                    Ok(id) => self.panel.asked(id, click),
                    Err(error) => {
                        if click {
                            host::toast(&error, true);
                        }
                        self.panel.ask_failed(error);
                    }
                }
            }
            Command::Look([x, y, z], radius) => {
                if let Err(error) = host::request_camera_focus(Vec3 { x, y, z }, radius) {
                    host::toast(&error, true);
                }
            }
            Command::Act(action) => {
                match host::dispatch_action(&action, self.panel.selected(), None) {
                    Ok(id) => self.panel.acted(id),
                    Err(error) => host::toast(&error, true),
                }
            }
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
        self.panel.ui().sync_to_host(&mut self.nodes)?;
        self.shown = Some(self.panel.clone());
        Ok(())
    }
}

impl ViewerPlugin for SiftPlugin {
    fn init(&mut self, _: InitInfo) -> Result<(), String> {
        ui::set_panel(
            &PanelSpecBuilder::new("Library", PanelAnchor::RightColumn)
                .width_px(330.)
                .max_height_px(600.)
                .build(),
        )?;
        self.refresh();
        self.show()
    }

    fn on_event(&mut self, event: ViewerEvent) {
        match event {
            ViewerEvent::FrameTick(seconds) => {
                if let Some(command) = self.panel.tick(seconds) {
                    self.run(command, false);
                }
            }
            ViewerEvent::SceneChanged(scene) => {
                self.panel.scene(Scene {
                    total: scene.total_points,
                    bounds: scene
                        .bounds_cube
                        .map(|(from, to)| ([from.x, from.y, from.z], [to.x, to.y, to.z])),
                    axes: scene.axis_labels.into_iter().flatten().collect(),
                    selected: scene
                        .selected_points
                        .into_iter()
                        .map(|p| p.point_key)
                        .collect(),
                    selected_count: scene.selected_count,
                });
            }
            ViewerEvent::UiClick(node) => {
                if let Some(command) = self.panel.clicked(node) {
                    self.run(command, true);
                }
            }
            ViewerEvent::UiToggle((node, on)) => self.panel.toggled(node, on),
            ViewerEvent::UiSelect((node, index)) => self.panel.chose(node, index),
            ViewerEvent::UiTextChange((node, text)) => self.panel.typed(node, text),
            ViewerEvent::UiTextSubmit((node, text)) => {
                if let Some(command) = self.panel.entered(node, text) {
                    self.run(command, true);
                }
            }
            ViewerEvent::BackendHttpResult((id, result)) => {
                let result = result.and_then(|(status, body)| panel::reply(status, body));
                if let Some(notice) = self.panel.answered(id, result) {
                    host::toast(&notice.text, notice.is_error);
                }
            }
            // The viewer shows what a finished action reports, but not why one
            // failed.
            ViewerEvent::BackendActionResult((id, result)) => {
                let next = self.panel.action_finished(id, result.is_ok());
                if let Err(error) = result {
                    host::toast(&error, true);
                }
                if let Some(command) = next {
                    self.run(command, true);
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

/// The error sift sends when a request fails.
#[derive(json::serde::Deserialize)]
#[serde(crate = "spatial_viewer_sdk::json::serde")]
struct Failure {
    error: String,
}
