//! Cheap, display-scoped invalidation for dashboard timers and animation.
//!
//! The dashboard is fed by several independent background projections.  Their
//! state remains current even while another workspace or a modal is visible,
//! but only the values that can change the next frame are included here.  The
//! snapshot is refreshed after a frame is drawn; checking a clock or animation
//! never mutates the dashboard or requests a redraw by itself.

pub(crate) use mj_core::clock::epoch_seconds;

use crate::render::{checkpoint_age, refresh_age, reset_duration, session_display_clock};
use crate::{DashboardState, Mode, SupportPane};

/// The values that were visible when the last frame was drawn.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct RenderChangeSnapshot {
    pub(crate) clock: RenderClockSignature,
    pub(crate) animation: RenderAnimationSignature,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct RenderClockSignature {
    sessions: Vec<DisplayedClock>,
    cpu: Vec<DisplayedClock>,
    capacity: Vec<DisplayedClock>,
    quota: Vec<DisplayedClock>,
    resume: Vec<DisplayedClock>,
    import_status: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Eq)]
struct DisplayedClock {
    key: String,
    value: String,
}

#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub(crate) struct RenderAnimationSignature {
    active: bool,
    frame: Option<&'static str>,
    modal_frame: Option<&'static str>,
}

impl DashboardState {
    /// Whether a dashboard clock has changed since the last drawn frame.
    ///
    /// Only text that actually contains a moving value is sampled.  Idle
    /// sessions, unrefreshed panes, and static reset strings therefore do not
    /// turn the once-per-second wakeup into a redraw.
    pub fn clock_changed(&self) -> bool {
        self.quota_providers.ready()
            || self.render_change_snapshot.clock != self.current_clock_signature()
    }

    /// Whether a visible dashboard spinner has advanced to another frame.
    ///
    /// The active flag is part of the signature so starting or settling the
    /// last spinner is noticed even when its previous frame happens to match
    /// the new idle signature.
    pub fn animation_changed(&self) -> bool {
        self.render_change_snapshot.animation != self.current_animation_signature()
    }

    /// Seed the time signatures with the values represented by the frame just
    /// drawn.  The event loop calls this after rendering, including frames
    /// requested by input or background content, so the next timer checks the
    /// displayed baseline rather than the previous timer check.
    pub fn acknowledge_render(&mut self) {
        self.render_change_snapshot.clock = self.current_clock_signature();
        self.render_change_snapshot.animation = self.current_animation_signature();
    }

    fn current_clock_signature(&self) -> RenderClockSignature {
        let now = epoch_seconds();
        RenderClockSignature {
            sessions: self.session_clock_signature(now),
            cpu: self.session_cpu_signature(),
            capacity: self.capacity_clock_signature(now),
            quota: self.quota_clock_signature(now),
            resume: self.resume_clock_signature(),
            import_status: match &self.mode {
                Mode::Importing(progress) => {
                    Some(crate::dialogs::import_progress_status(progress).to_string())
                }
                _ => None,
            },
        }
    }

    fn current_animation_signature(&self) -> RenderAnimationSignature {
        let active = self.visible_animation_active();
        RenderAnimationSignature {
            active,
            frame: active.then(|| {
                mj_chat::spinner::compact_frame(self.config.spinner, mj_chat::spinner::elapsed_ms())
            }),
            modal_frame: match &self.mode {
                Mode::ResumeDialog(dialog) if dialog.is_scanning() => {
                    Some(mj_chat::spinner::compact_frame(
                        self.config.spinner,
                        dialog.opened_at.elapsed().as_millis(),
                    ))
                }
                _ => None,
            },
        }
    }

    /// A session row belongs to the current tab while the record is still
    /// active, or while an explicit operation keeps its row on screen.
    pub(crate) fn session_is_visible(&self, session_id: &str) -> bool {
        self.ordered_session_position(session_id)
            .is_some_and(|index| self.session_row_is_visible_at(index))
    }

    /// `session_row_areas` is populated by the last rendered Sessions table.
    /// Before the first frame there is no viewport to consult, so an active
    /// workspace row is treated as visible and the first projection can still
    /// request that frame. Once geometry exists, only rows in that viewport
    /// participate in feed invalidation and timer signatures.
    pub(crate) fn session_row_is_visible_at(&self, index: usize) -> bool {
        self.session_row_areas.is_empty()
            || self
                .session_row_areas
                .iter()
                .any(|(visible_index, _)| *visible_index == index)
    }

    /// Whether a change to a support projection can be seen on the dashboard.
    /// Minimized panes still show their one-line summary, so all three panes
    /// count as visible whenever the dashboard has a workspace selected. A
    /// target-capacity sample is also used by the New and Resume wizards.
    pub(crate) fn support_projection_visible(&self, pane: SupportPane) -> bool {
        if self.active_workspace_id().is_none() {
            return false;
        }
        if matches!(self.mode, Mode::New(_) | Mode::Resume(_)) {
            return pane == SupportPane::Targets;
        }
        if self.modal_open() {
            return false;
        }
        self.pane_areas.is_none_or(|areas| {
            let index = match pane {
                SupportPane::Sessions => 0,
                SupportPane::Targets => 1,
                SupportPane::Quota => 2,
                SupportPane::Notifications => {
                    return self
                        .notifications_area
                        .is_some_and(|area| area.width > 0 && area.height > 0);
                }
            };
            let area = areas[index];
            area.width > 0 && area.height > 0
        })
    }

    fn session_cpu_signature(&self) -> Vec<DisplayedClock> {
        if let Mode::SessionCpuReport(dialog) = &self.mode {
            return crate::session_cpu_report::report_lines(self, dialog.metric.get())
                .into_iter()
                .enumerate()
                .map(|(index, line)| DisplayedClock {
                    key: index.to_string(),
                    value: line.to_string(),
                })
                .collect();
        }
        if !self.support_projection_visible(SupportPane::Sessions) {
            return Vec::new();
        }
        self.ordered_sessions()
            .into_iter()
            .enumerate()
            .filter(|(index, _)| self.session_row_is_visible_at(*index))
            .filter_map(|(_, session)| {
                let share = self
                    .cpu_share(&session.id)
                    .filter(|share| share.permille >= 10)?;
                Some(DisplayedClock {
                    key: session.id.clone(),
                    value: share.label(),
                })
            })
            .collect()
    }

    fn session_clock_signature(&self, now: u64) -> Vec<DisplayedClock> {
        let mut clocks = Vec::new();
        for (index, session) in self.ordered_sessions().into_iter().enumerate() {
            if !self.session_row_is_visible_at(index) {
                continue;
            }
            let detail = self.session_details.get(&session.id);
            let operation = self.session_operations.get(&session.id);
            if let Some(value) = session_display_clock(
                self,
                session,
                detail,
                self.session_reviews(&session.id),
                self.unreachable_sessions.contains(&session.id),
                operation,
                now,
            ) {
                clocks.push(DisplayedClock {
                    key: format!("session:{}:elapsed", session.id),
                    value,
                });
            }
            if let Some(value) = recovery_age_clock(session, self, now) {
                clocks.push(DisplayedClock {
                    key: format!("session:{}:recovery", session.id),
                    value,
                });
            }
        }
        clocks
    }

    fn capacity_clock_signature(&self, now: u64) -> Vec<DisplayedClock> {
        if !self.support_projection_visible(SupportPane::Targets) {
            return Vec::new();
        }
        self.capacity_details
            .iter()
            .filter_map(|(id, detail)| {
                let sampled_at = detail.reading.sampled_at_epoch_seconds?;
                if detail.reading.probe_error.is_some()
                    || !mj_core::targets::capacity_sample_is_stale(sampled_at, now)
                {
                    return None;
                }
                Some(DisplayedClock {
                    key: format!("capacity:{id}"),
                    value: refresh_age(now, sampled_at),
                })
            })
            .collect()
    }

    fn quota_clock_signature(&self, now: u64) -> Vec<DisplayedClock> {
        let mut clocks = Vec::new();
        if !self.support_projection_visible(SupportPane::Quota) {
            return clocks;
        }
        if self.quota_refreshing.is_empty() && !self.quotas.is_empty() {
            // The same text the title draws, so a hold ending or the age
            // ticking over redraws it.
            clocks.push(DisplayedClock {
                key: "quota:refreshed".to_owned(),
                value: crate::render::quota_refresh_status(&self.quotas, now),
            });
        }

        let providers = crate::render::quota_pools::provider_pools(
            &self.config,
            &self.quotas,
            &self.quota_providers,
            now,
        );
        // A reading crossing its reset changes pool totals and detail rows while the
        // countdowns stay at `0m`, so count the windows awaiting a reading
        // (the minimized line shows the totals too).
        let members = || {
            providers
                .iter()
                .flat_map(|provider| &provider.pools)
                .flat_map(|pool| &pool.members)
        };
        let awaiting = members().filter(|member| member.awaiting_reading).count();
        let five_awaiting = members()
            .filter(|member| member.five_hour_awaiting_reading)
            .count();
        let fable_awaiting = members()
            .filter(|member| member.fable_awaiting_reading)
            .count();
        clocks.push(DisplayedClock {
            key: "quota:awaiting-reading".to_owned(),
            value: format!("{awaiting}/{five_awaiting}/{fable_awaiting}"),
        });
        if self.pane_size(SupportPane::Quota) != crate::PaneSize::Minimized {
            use crate::render::quota_pools::{
                profile_status, provider_status_summary, provider_text_expanded,
            };
            for provider in providers {
                let text_expanded = provider_text_expanded(&provider, &self.quota_expanded);
                for pool in &provider.pools {
                    let expanded = pool.is_expanded(&self.quota_expanded);
                    for member in &pool.members {
                        clocks.push(DisplayedClock {
                            key: format!("quota:{:?}:{}:weekly", pool.key, member.id),
                            value: reset_duration(member.reset, now),
                        });
                        if expanded && let Some(five) = &member.five_hour {
                            clocks.push(DisplayedClock {
                                key: format!("quota:{:?}:{}:five-hour", pool.key, member.id),
                                value: reset_duration(five.resets_at_epoch_seconds, now),
                            });
                        }
                        if expanded && let Some(fable) = &member.fable {
                            clocks.push(DisplayedClock {
                                key: format!("quota:{:?}:{}:fable", pool.key, member.id),
                                value: reset_duration(fable.resets_at_epoch_seconds, now),
                            });
                        }
                        if expanded && let Some(note) = &member.note {
                            clocks.push(DisplayedClock {
                                key: format!("quota:{}:hold", member.id),
                                value: note.clone(),
                            });
                        }
                    }
                }
                if text_expanded {
                    for (id, label) in provider.text {
                        clocks.push(DisplayedClock {
                            key: format!("quota:{id}:status"),
                            value: profile_status(&id, &label, &self.quota_refreshing).into_owned(),
                        });
                    }
                } else if provider.text_header().is_some() {
                    clocks.push(DisplayedClock {
                        key: format!("quota:{:?}:status", provider.provider),
                        value: provider_status_summary(&provider, &self.quota_refreshing),
                    });
                }
            }
        }
        clocks
    }

    fn resume_clock_signature(&self) -> Vec<DisplayedClock> {
        let Mode::ResumeDialog(dialog) = &self.mode else {
            return Vec::new();
        };
        let now = crate::resume::display_now();
        let offset = dialog
            .form
            .borrow()
            .list_offset(crate::resume::ResumeFocus::Sessions);
        let height = self
            .frame_surfaces
            .surface(mj_chat::selection::SurfaceId::ResumeList)
            .map_or(usize::MAX, |surface| {
                usize::from(surface.rect.height.saturating_sub(1))
            });
        self.resume_rows
            .iter()
            .enumerate()
            .skip(offset)
            .take(height)
            .map(|(index, row)| DisplayedClock {
                key: index.to_string(),
                value: crate::resume::format_last_active(&now, row.last_activity_ms),
            })
            .collect()
    }

    fn visible_animation_active(&self) -> bool {
        let sessions = self
            .ordered_sessions()
            .into_iter()
            .enumerate()
            .any(|(index, session)| {
                if !self.session_row_is_visible_at(index) {
                    return false;
                }
                let primary = self.session_is_working(&session.id);
                let transition = self
                    .transition_kind(&session.id)
                    .is_some_and(|_| session.last_error.is_none());
                primary || transition
            });
        let opening = self
            .opening_session()
            .is_some_and(|session_id| self.session_is_visible(session_id));
        let modal = match &self.mode {
            Mode::TargetActions(dialog) => dialog.testing.is_some(),
            _ => false,
        };
        sessions || opening || modal
    }
}

fn recovery_age_clock(
    session: &mj_core::state::SessionRecord,
    dashboard: &DashboardState,
    now: u64,
) -> Option<String> {
    if session.last_checkpoint_error.is_none()
        || dashboard.transition_kind(&session.id).is_some()
        || dashboard.transition_failure_kind(&session.id).is_some()
    {
        return None;
    }
    if let Some(time) = session.latest_recovery_copy_at_ms() {
        return Some(crate::render::checkpoint_age_ms(now, time));
    }
    let checkpoint = session.checkpoint.as_ref()?;
    Some(checkpoint_age(now, &checkpoint.created_at))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::SessionOperationKind;
    use crate::test_support::{dashboard_with_session, running_session, stopped_session};

    #[test]
    fn idle_dashboard_has_no_clock_to_advance() {
        let mut dashboard = dashboard_with_session(stopped_session());
        dashboard.acknowledge_render();

        assert!(!dashboard.clock_changed());
    }

    #[test]
    fn visible_operation_clock_advances_without_rendering() {
        let mut dashboard = dashboard_with_session(running_session());
        dashboard.begin_session_operation_at(
            "session-1".into(),
            SessionOperationKind::Launching,
            None,
            epoch_seconds().saturating_sub(1),
        );
        dashboard.acknowledge_render();
        assert!(!dashboard.clock_changed());

        dashboard.render_change_snapshot.clock.sessions[0].value = "0s".into();
        assert!(dashboard.clock_changed());
    }

    #[test]
    fn quota_reading_crossing_its_reset_changes_the_clock() {
        let mut dashboard = dashboard_with_session(stopped_session());
        let now = epoch_seconds();
        let quota: mj_client::quota::ProfileQuota = serde_json::from_value(serde_json::json!({
            "profile_id": "claude",
            "harness": "claude",
            "refreshed_at_epoch_seconds": now - 3600,
            "windows": [{
                "label": "Week",
                "duration_seconds": 604800,
                "remaining_percent": 50,
                "resets_at_epoch_seconds": now + 1,
            }, {
                "label": "Week (Fable)",
                "duration_seconds": 604800,
                "model_scope": "fable",
                "remaining_percent": 20,
                "resets_at_epoch_seconds": now + 121,
            }],
        }))
        .unwrap();
        dashboard.config.profiles.insert(
            "claude".into(),
            mj_core::config::HarnessProfile::new(mj_core::config::HarnessKind::Claude, "/x"),
        );
        dashboard.quotas.insert("claude".into(), quota);
        let pool = dashboard.quota_pools()[0].pools[0].key.clone();
        dashboard
            .quota_expanded
            .insert(crate::render::quota_pools::QuotaGroup::Pool(pool));
        let before = dashboard.quota_clock_signature(now);
        let after = dashboard.quota_clock_signature(now + 2);
        let awaiting = |clocks: &[DisplayedClock]| {
            clocks
                .iter()
                .find(|clock| clock.key == "quota:awaiting-reading")
                .map(|clock| clock.value.clone())
        };
        assert_eq!(awaiting(&before).as_deref(), Some("0/0/0"));
        assert_eq!(awaiting(&after).as_deref(), Some("1/0/0"));
        let fable = |clocks: &[DisplayedClock]| {
            clocks
                .iter()
                .find(|clock| clock.key.ends_with(":claude:fable"))
                .map(|clock| clock.value.clone())
        };
        assert_eq!(fable(&before).as_deref(), Some("2m"));
        assert_eq!(fable(&after).as_deref(), Some("1m"));
        let after_fable = dashboard.quota_clock_signature(now + 122);
        assert_eq!(awaiting(&after_fable).as_deref(), Some("1/0/1"));
    }
}
