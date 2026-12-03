//! ACP form elicitation shapes shared by the runtime, relay, and chat UI.
//!
//! Requests are parsed from the original ACP form parameters so Mjolnir can
//! enforce request size limits, reject malformed supported fields with a
//! reason, and preserve extension formats and harness metadata. The SDK
//! `StringFormat` is a closed enum, and SDK defaults silently drop malformed
//! values. Claude, Codex, and Antigravity conventions share this one
//! interpretation.

use std::collections::{BTreeMap, BTreeSet};

use anyhow::{Context, Result, bail, ensure};
use serde::{Deserialize, Serialize};
use serde_json::{Map, Value};

/// Resolution action for a request refused while the operator is away.
pub const OPERATOR_AWAY_ACTION: &str = "away";

/// Worker-owned permission forms use this namespace in durable resolution records.
pub const TOOL_PERMISSION_ID_PREFIX: &str = "tool-permission-";

pub const MAX_ELICITATION_BYTES: usize = 64 * 1024;
const MAX_FIELDS: usize = 32;
const MAX_OPTIONS: usize = 100;
const MAX_TEXT_BYTES: usize = 16 * 1024;

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ElicitationRequest {
    pub id: String,
    pub message: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub title: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    pub fields: Vec<ElicitationField>,
    /// Set when the form shows a tool permission request. Its Skip rejects
    /// only that tool call and its Cancel stops the agent's turn.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_permission: Option<ToolPermissionForm>,
}

/// What a tool permission form offers beyond the request's own options.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ToolPermissionForm {
    /// The raw ACP tool call ID when the call belongs to this transcript.
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub tool_call_id: Option<String>,
    /// Whether the request has a one-time rejection for Skip to select. A
    /// request without one offers no Skip.
    pub skip: bool,
}

impl ElicitationRequest {
    /// Render a question for an agent receiving it through its mailbox.
    pub fn question_text(&self) -> String {
        let mut lines = vec![self.message.clone()];
        lines.extend(self.title.iter().cloned());
        lines.extend(self.description.iter().cloned());
        for field in &self.fields {
            lines.push(format!("\n{}", field.title));
            lines.extend(field.description.iter().cloned());
            if let ElicitationFieldKind::SingleSelect { options, .. }
            | ElicitationFieldKind::MultiSelect { options, .. } = &field.kind
            {
                for option in options {
                    lines.push(format!("- {}", option.title));
                    lines.extend(option.description.iter().cloned());
                }
            }
        }
        lines.join("\n")
    }

    /// Whether a managed child sends this form to its parent agent instead of
    /// a person. A parent answers questions with a message, but it has no
    /// way to grant a tool permission or approve a plan, so those stay open
    /// for a person, as harnesses do for their native sub-agents. A secret
    /// stays with the person too: a message would keep it in plain text,
    /// where a form answer is masked.
    #[must_use]
    pub fn goes_to_parent(&self) -> bool {
        self.tool_permission.is_none()
            && !crate::acp::is_plan_review_id(&self.id)
            && !self.fields.iter().any(|field| field.secret)
    }

    /// Whether the form offers Skip (the `decline` action). Every surface
    /// asks this, and [`Self::harness_response`] refuses a Skip it denies.
    #[must_use]
    pub fn offers_skip(&self) -> bool {
        self.tool_permission.as_ref().is_none_or(|form| form.skip)
    }

    pub fn from_acp_params(id: impl Into<String>, params: Value) -> Result<Self> {
        let encoded = serde_json::to_vec(&params).context("serialize ACP elicitation request")?;
        ensure!(
            encoded.len() <= MAX_ELICITATION_BYTES,
            "elicitation request exceeds {MAX_ELICITATION_BYTES} bytes"
        );
        let params = object(&params, "elicitation params")?;
        ensure!(
            string(params, "mode")? == "form",
            "Mjolnir only supports form elicitations"
        );
        ensure!(
            params.get("sessionId").and_then(Value::as_str).is_some()
                || params.get("requestId").is_some(),
            "elicitation has no sessionId or requestId scope"
        );
        let message = string(params, "message")?.to_owned();
        ensure_text(&message, "elicitation message")?;
        let schema = object(
            params
                .get("requestedSchema")
                .context("form elicitation has no requestedSchema")?,
            "requestedSchema",
        )?;
        if let Some(kind) = schema.get("type").and_then(Value::as_str) {
            ensure!(kind == "object", "requestedSchema type must be object");
        }
        let title = optional_text(schema, "title")?;
        let description = optional_text(schema, "description")?;
        let properties = schema
            .get("properties")
            .map(|value| object(value, "requestedSchema.properties"))
            .transpose()?
            .cloned()
            .unwrap_or_default();
        ensure!(
            properties.len() <= MAX_FIELDS,
            "elicitation has more than {MAX_FIELDS} fields"
        );
        let required = string_set(schema.get("required"), "requestedSchema.required")?;
        let mut fields = properties
            .iter()
            .map(|(field_id, schema)| parse_field(field_id, schema, required.contains(field_id)))
            .collect::<Result<Vec<_>>>()?;
        pair_antigravity_companions(&mut fields);
        Ok(Self {
            id: id.into(),
            message,
            title,
            description,
            fields,
            tool_permission: None,
        })
    }

    /// Whether a submitted answer satisfies this request's own schema.
    pub fn validate_response(&self, response: &ElicitationResponse) -> Result<(), String> {
        self.harness_response(response.clone()).map(drop)
    }

    /// The answer the harness receives for a submitted one, or why the
    /// submitted answer does not fit this request.
    ///
    /// Every surface (terminal, web, `mj respond`) submits each field's own
    /// value: a select's picks, and the text of its companion field. How the
    /// two combine depends on the companion's [`CompanionRole`]:
    ///
    /// - [`CompanionRole::Alongside`] (claude-agent-acp's "Other") goes beside
    ///   any pick: the bridge joins a multi-select's picks with the text and
    ///   attaches the text to a single pick as a note, so both are forwarded.
    /// - [`CompanionRole::Alternative`] (codex-acp's note and Antigravity's
    ///   `qN_other`) is the answer in place of a pick, so a pick sent with it
    ///   is refused. On a required select (codex-acp), its text becomes the
    ///   select's own value — the Air convention codex-acp reads on both its
    ///   question paths (`typedChoiceAnswer` and the async answer). On an
    ///   optional select (Antigravity), its text stays under the companion's
    ///   own key (`qN_other`), because `agy` filters `qN` strictly against
    ///   option IDs and decodes write-ins only from `qN_other`.
    /// - [`CompanionRole::Detail`] (plan-review feedback on Revise) goes with
    ///   its option.
    ///
    /// A required select answered only by its companion gets the text as its
    /// own value, so the harness never receives an answer that omits a
    /// required field. Only that move puts text outside the offered options
    /// into a select; a submitted select value must still be one of them.
    ///
    /// Surfaces that answer out of band — the phone posts an answer over
    /// HTTP — can send content for a request the agent has already replaced,
    /// or content the agent never offered. Checking the answer against the
    /// fields this request actually published means a stale or malformed
    /// payload is refused instead of being forwarded as something the
    /// harness never asked for.
    pub fn harness_response(
        &self,
        response: ElicitationResponse,
    ) -> Result<ElicitationResponse, String> {
        let ElicitationResponse::Accept { mut content } = response else {
            if response == ElicitationResponse::Decline && !self.offers_skip() {
                return Err(
                    "this permission request offers no one-time rejection to skip with; \
                     choose one of its options, or cancel to stop the turn"
                        .to_owned(),
                );
            }
            return Ok(response);
        };
        for (id, value) in &content {
            let Some(field) = self.fields.iter().find(|field| field.id == *id) else {
                return Err(format!("{id:?} is not a field of this request"));
            };
            validate_field_value(field, value)?;
        }
        for field in &self.fields {
            let Some((companion, role)) = self.companion(field) else {
                continue;
            };
            let companion = &self.fields[companion];
            let Some(ElicitationValue::String(text)) = content.get(&companion.id) else {
                continue;
            };
            if text.trim().is_empty() {
                continue;
            }
            if content.contains_key(&field.id) {
                if role == CompanionRole::Alternative {
                    return Err(format!(
                        "{} takes either an offered option or {}, not both",
                        field.title, companion.title
                    ));
                }
                continue;
            }
            // Detail belongs to its option and never answers the select; an
            // optional select's companion answers under its own field id
            // (Claude's "Other" and Antigravity's `qN_other` both read write-ins
            // there, while a required select like Codex's `user_note` moves the
            // text into the select's own field).
            match role {
                CompanionRole::Detail => continue,
                CompanionRole::Alongside | CompanionRole::Alternative if !field.required => {
                    continue;
                }
                CompanionRole::Alongside | CompanionRole::Alternative => {}
            }
            let Some(ElicitationValue::String(text)) = content.remove(&companion.id) else {
                unreachable!("the companion answer was just read as text")
            };
            let value = match field.kind {
                ElicitationFieldKind::MultiSelect { .. } => {
                    ElicitationValue::StringArray(vec![text])
                }
                _ => ElicitationValue::String(text),
            };
            content.insert(field.id.clone(), value);
        }
        for field in self.fields.iter().filter(|field| field.required) {
            match content.get(&field.id) {
                None => return Err(format!("{} is required", field.title)),
                Some(ElicitationValue::String(text)) if text.trim().is_empty() => {
                    return Err(format!("{} is required", field.title));
                }
                Some(_) => {}
            }
        }
        Ok(ElicitationResponse::Accept { content })
    }

    /// `select`'s companion text field and its role: the field whose
    /// `custom_answer_for` names `select`, as its index in `fields`. The first
    /// one counts. This is the one rule every Rust surface lays out by; the
    /// web viewer's `buildElicitationForm` mirrors it.
    #[must_use]
    pub fn companion(&self, select: &ElicitationField) -> Option<(usize, CompanionRole)> {
        if !matches!(
            select.kind,
            ElicitationFieldKind::SingleSelect { .. } | ElicitationFieldKind::MultiSelect { .. }
        ) {
            return None;
        }
        self.fields
            .iter()
            .position(|field| {
                field.custom_answer_for.as_deref() == Some(select.id.as_str())
                    && matches!(field.kind, ElicitationFieldKind::Text { .. })
            })
            .map(|index| (index, self.fields[index].companion_role()))
    }

    /// Companion answers inherit the secrecy of the field they answer.
    #[must_use]
    pub fn field_is_secret(&self, field: &ElicitationField) -> bool {
        field.secret
            || field
                .custom_answer_for
                .as_ref()
                .and_then(|id| self.fields.iter().find(|parent| parent.id == *id))
                .is_some_and(|parent| parent.secret)
    }

    fn submitted_fields<'a>(
        &'a self,
        content: &'a BTreeMap<String, ElicitationValue>,
    ) -> impl Iterator<Item = (&'a ElicitationField, &'a str, &'a ElicitationValue)> {
        self.fields.iter().filter_map(|field| {
            let value = content.get(&field.id)?;
            let parent = field
                .custom_answer_for
                .as_ref()
                .and_then(|id| self.fields.iter().find(|parent| parent.id == *id));
            let title = parent
                .filter(|parent| !content.contains_key(&parent.id))
                .map_or(field.title.as_str(), |parent| parent.title.as_str());
            Some((field, title, value))
        })
    }

    /// Extract human answers without using harness labels as values.
    pub fn trusted_answers(
        &self,
        response: &ElicitationResponse,
    ) -> Vec<crate::guardian::TrustedUserAnswerField> {
        let ElicitationResponse::Accept { content } = response else {
            return Vec::new();
        };
        self.submitted_fields(content)
            .map(|(field, title, value)| {
                let secret = self.field_is_secret(field);
                let selected_option = match (&field.kind, value) {
                    (
                        ElicitationFieldKind::SingleSelect { options, .. },
                        ElicitationValue::String(value),
                    ) => options.iter().any(|option| option.value == *value),
                    (
                        ElicitationFieldKind::MultiSelect { options, .. },
                        ElicitationValue::StringArray(values),
                    ) => {
                        !values.is_empty()
                            && values
                                .iter()
                                .all(|value| options.iter().any(|option| option.value == *value))
                    }
                    _ => false,
                };
                let (value, option_label) = if selected_option {
                    let displayed = if secret {
                        "[hidden]".to_owned()
                    } else {
                        field.reply_value_text(value)
                    };
                    (String::new(), Some(displayed))
                } else {
                    let entered = if secret {
                        "[hidden]".to_owned()
                    } else {
                        match value {
                            ElicitationValue::String(text) => text.clone(),
                            ElicitationValue::StringArray(values) => values.join(", "),
                            ElicitationValue::Integer(number) => number.to_string(),
                            ElicitationValue::Number(number) => number.to_string(),
                            ElicitationValue::Boolean(flag) => flag.to_string(),
                        }
                    };
                    (entered, None)
                };
                crate::guardian::TrustedUserAnswerField {
                    field_label: title.to_owned(),
                    selected_option,
                    value,
                    option_label,
                }
            })
            .collect()
    }

    /// The user's reply for conversation history. Mask secrets here, before
    /// the runtime event or durable journal can retain them.
    pub fn reply_text(&self, response: &ElicitationResponse) -> String {
        let mut lines = vec![
            self.title.as_ref().unwrap_or(&self.message).clone(),
            String::new(),
        ];
        match response {
            ElicitationResponse::Accept { content } => {
                for (field, title, value) in self.submitted_fields(content) {
                    let text = if self.field_is_secret(field) {
                        "[hidden]".to_owned()
                    } else {
                        field.reply_value_text(value)
                    };
                    lines.push(format!("{title}: {text}"));
                }
                if lines.len() == 2 {
                    lines.push("Accepted".to_owned());
                }
            }
            ElicitationResponse::Decline => lines.push("Skipped".to_owned()),
            ElicitationResponse::Cancel => lines.push("Cancelled".to_owned()),
        }
        lines.join("\n")
    }
}

/// Whether one answered value satisfies the constraints of the field it
/// answers. Presence and required-ness are the caller's business: this checks
/// only that the value the caller does have is one the schema allows.
pub fn validate_field_value(
    field: &ElicitationField,
    value: &ElicitationValue,
) -> Result<(), String> {
    match (&field.kind, value) {
        (
            ElicitationFieldKind::Text {
                min_length,
                max_length,
                pattern,
                format,
                ..
            },
            ElicitationValue::String(value),
        ) => {
            let length = value.chars().count();
            if min_length.is_some_and(|minimum| length < minimum) {
                return Err(format!("{} is too short", field.title));
            }
            if max_length.is_some_and(|maximum| length > maximum) {
                return Err(format!("{} is too long", field.title));
            }
            if pattern.as_ref().is_some_and(|pattern| {
                !regex::Regex::new(pattern)
                    .expect("validated pattern")
                    .is_match(value)
            }) {
                return Err(format!(
                    "{} does not match the required format",
                    field.title
                ));
            }
            if let Some(format) = format {
                validate_text_format(value, format)
                    .map_err(|message| format!("{} {message}", field.title))?;
            }
            Ok(())
        }
        (ElicitationFieldKind::SingleSelect { options, .. }, ElicitationValue::String(value)) => {
            if options.iter().any(|option| option.value == *value) {
                Ok(())
            } else {
                Err(format!("{} is not one of the offered options", field.title))
            }
        }
        (
            ElicitationFieldKind::MultiSelect {
                options,
                min_items,
                max_items,
                ..
            },
            ElicitationValue::StringArray(values),
        ) => {
            if min_items.is_some_and(|minimum| values.len() < minimum) {
                return Err(format!("{} needs more selections", field.title));
            }
            if max_items.is_some_and(|maximum| values.len() > maximum) {
                return Err(format!("{} has too many selections", field.title));
            }
            if values
                .iter()
                .all(|value| options.iter().any(|option| option.value == *value))
            {
                Ok(())
            } else {
                Err(format!("{} is not one of the offered options", field.title))
            }
        }
        (ElicitationFieldKind::Boolean { .. }, ElicitationValue::Boolean(_)) => Ok(()),
        (
            ElicitationFieldKind::Integer {
                minimum, maximum, ..
            },
            ElicitationValue::Integer(value),
        ) => {
            if minimum.is_some_and(|minimum| *value < minimum)
                || maximum.is_some_and(|maximum| *value > maximum)
            {
                return Err(format!("{} is outside the allowed range", field.title));
            }
            Ok(())
        }
        (
            ElicitationFieldKind::Number {
                minimum, maximum, ..
            },
            value @ (ElicitationValue::Number(_) | ElicitationValue::Integer(_)),
        ) => {
            // JSON carries a whole number for a `number` field as an integer,
            // and an untagged decode reports it as one, so both arrive here.
            #[allow(clippy::cast_precision_loss)]
            let value = match value {
                ElicitationValue::Number(value) => *value,
                ElicitationValue::Integer(value) => *value as f64,
                _ => unreachable!("matched number or integer"),
            };
            if !value.is_finite()
                || minimum.is_some_and(|minimum| value < minimum)
                || maximum.is_some_and(|maximum| value > maximum)
            {
                return Err(format!("{} is outside the allowed range", field.title));
            }
            Ok(())
        }
        _ => Err(format!("{} has an incompatible value", field.title)),
    }
}

/// String formats the ACP schema can request. Unknown formats are accepted:
/// the schema keyword is open-ended and refusing an answer over a format Hel
/// does not model would block a question the agent can otherwise use.
fn validate_text_format(value: &str, format: &str) -> Result<(), &'static str> {
    match format {
        "email"
            if !value.split_once('@').is_some_and(|(local, domain)| {
                !local.is_empty() && domain.contains('.') && !domain.starts_with('.')
            }) =>
        {
            Err("must be an email address")
        }
        "uri" if url::Url::parse(value).is_err() => Err("must be a URI"),
        "date" if chrono::NaiveDate::parse_from_str(value, "%Y-%m-%d").is_err() => {
            Err("must be a YYYY-MM-DD date")
        }
        "date-time" if chrono::DateTime::parse_from_rfc3339(value).is_err() => {
            Err("must be an RFC 3339 date-time")
        }
        _ => Ok(()),
    }
}

/// The `custom_answer_option` of a companion that goes beside any pick of its
/// select, or answers on its own when nothing is picked.
///
/// It is not an option value. It rides in the existing field so the relayed,
/// journaled and stored form keeps its shape: a reader from before it finds
/// no option of that value and treats the companion as the select's
/// free-text alternative, the earlier behavior, which the bridge also reads.
pub const COMPANION_ALONGSIDE: &str = "\u{1f}alongside";

/// How a select's companion text field (the field whose `custom_answer_for`
/// names the select) takes part in the select's answer. The parser decides it
/// from the bridge's own marker on the field.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CompanionRole {
    /// The answer in place of any pick: codex-acp's `user_note`, which its
    /// async question path reads instead of the pick, and Antigravity's
    /// `qN_other` free-form alternative.
    Alternative,
    /// Beside any pick, or the whole answer when nothing is picked:
    /// claude-agent-acp's "Other" ("Type your own answer, or add a note to
    /// the option you chose above").
    Alongside,
    /// The detail of the one option `custom_answer_option` names, sent with
    /// it: Mjolnir's plan-review feedback on Revise.
    Detail,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct ElicitationField {
    pub id: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    pub required: bool,
    #[serde(default)]
    pub secret: bool,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub custom_answer_for: Option<String>,
    /// For a companion: the option its text belongs to, or
    /// [`COMPANION_ALONGSIDE`]. See [`ElicitationField::companion_role`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub custom_answer_option: Option<String>,
    #[serde(flatten)]
    pub kind: ElicitationFieldKind,
}

impl ElicitationField {
    /// The role this field plays as a companion. Only meaningful for a text
    /// field whose `custom_answer_for` names a select.
    #[must_use]
    pub fn companion_role(&self) -> CompanionRole {
        match self.custom_answer_option.as_deref() {
            None => CompanionRole::Alternative,
            Some(COMPANION_ALONGSIDE) => CompanionRole::Alongside,
            Some(_) => CompanionRole::Detail,
        }
    }

    fn reply_value_text(&self, value: &ElicitationValue) -> String {
        let option_title = |value: &str| match &self.kind {
            ElicitationFieldKind::SingleSelect { options, .. }
            | ElicitationFieldKind::MultiSelect { options, .. } => options
                .iter()
                .find(|option| option.value == value)
                .map_or(value, |option| option.title.as_str())
                .to_owned(),
            _ => value.to_owned(),
        };
        match value {
            ElicitationValue::String(value) => option_title(value),
            ElicitationValue::StringArray(values) => values
                .iter()
                .map(|value| option_title(value))
                .collect::<Vec<_>>()
                .join(", "),
            ElicitationValue::Integer(value) => value.to_string(),
            ElicitationValue::Number(value) => value.to_string(),
            ElicitationValue::Boolean(value) => if *value { "Yes" } else { "No" }.to_owned(),
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "kind", rename_all = "snake_case", deny_unknown_fields)]
pub enum ElicitationFieldKind {
    Text {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        default: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        min_length: Option<usize>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        max_length: Option<usize>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        pattern: Option<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        format: Option<String>,
    },
    SingleSelect {
        options: Vec<ElicitationOption>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        default: Option<String>,
    },
    MultiSelect {
        options: Vec<ElicitationOption>,
        #[serde(default, skip_serializing_if = "Vec::is_empty")]
        default: Vec<String>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        min_items: Option<usize>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        max_items: Option<usize>,
    },
    Boolean {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        default: Option<bool>,
    },
    Integer {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        default: Option<i64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        minimum: Option<i64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        maximum: Option<i64>,
    },
    Number {
        #[serde(default, skip_serializing_if = "Option::is_none")]
        default: Option<f64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        minimum: Option<f64>,
        #[serde(default, skip_serializing_if = "Option::is_none")]
        maximum: Option<f64>,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ElicitationOption {
    pub value: String,
    pub title: String,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub preview: Option<String>,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "action", rename_all = "snake_case", deny_unknown_fields)]
pub enum ElicitationResponse {
    Accept {
        #[serde(default, skip_serializing_if = "BTreeMap::is_empty")]
        content: BTreeMap<String, ElicitationValue>,
    },
    Decline,
    Cancel,
}

impl ElicitationResponse {
    pub const fn action_name(&self) -> &'static str {
        match self {
            Self::Accept { .. } => "accept",
            Self::Decline => "decline",
            Self::Cancel => "cancel",
        }
    }
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(untagged)]
pub enum ElicitationValue {
    String(String),
    Integer(i64),
    Number(f64),
    Boolean(bool),
    StringArray(Vec<String>),
}

fn parse_field(field_id: &str, value: &Value, required: bool) -> Result<ElicitationField> {
    ensure_text(field_id, "elicitation field id")?;
    let schema = object(value, &format!("schema for field {field_id:?}"))?;
    let title = optional_text(schema, "title")?.unwrap_or_else(|| field_id.to_owned());
    let description = optional_text(schema, "description")?;
    let meta = schema.get("_meta").and_then(Value::as_object);
    let codex = meta
        .and_then(|meta| meta.get("codex"))
        .and_then(Value::as_object);
    let secret = codex
        .and_then(|meta| meta.get("isSecret"))
        .and_then(Value::as_bool)
        .unwrap_or(false);
    // A companion names its select with the bridge's own marker, and the
    // marker also says how its text relates to the pick. codex-acp's note
    // (`_meta.codex`, `role: "user_note"`) is the answer in place of a pick;
    // claude-agent-acp's "Other" (the Air `customAnswer` key, sent because
    // Mjolnir declares `_meta.jetbrains.air`) goes beside it.
    let air_custom_answer = meta
        .and_then(|meta| meta.get("jetbrains"))
        .and_then(|jetbrains| jetbrains.get("air"))
        .and_then(|air| air.get("customAnswer"))
        .and_then(Value::as_object);
    let codex_note_for = codex
        .filter(|meta| meta.get("role").and_then(Value::as_str) == Some("user_note"))
        .and_then(|meta| meta.get("questionId"))
        .and_then(Value::as_str);
    let claude_other_for = air_custom_answer
        .filter(|meta| meta.get("isCustomAnswer").and_then(Value::as_bool) == Some(true))
        .and_then(|meta| meta.get("questionId"))
        .and_then(Value::as_str);
    let (custom_answer_for, custom_answer_option) = match (codex_note_for, claude_other_for) {
        (Some(question), _) => (Some(question.to_owned()), None),
        (None, Some(question)) => (
            Some(question.to_owned()),
            Some(COMPANION_ALONGSIDE.to_owned()),
        ),
        (None, None) => (None, None),
    };
    let kind = match string(schema, "type")? {
        "string" => {
            let options = parse_string_options(schema)?;
            if options.is_empty() {
                let pattern = optional_text(schema, "pattern")?;
                if let Some(pattern) = &pattern {
                    regex::Regex::new(pattern)
                        .with_context(|| format!("field {field_id:?} has an invalid pattern"))?;
                }
                ElicitationFieldKind::Text {
                    default: optional_text(schema, "default")?,
                    min_length: optional_usize(schema, "minLength")?,
                    max_length: optional_usize(schema, "maxLength")?,
                    pattern,
                    format: optional_text(schema, "format")?,
                }
            } else {
                let default = optional_text(schema, "default")?.or_else(|| {
                    recommended_options(&options)
                        .next()
                        .or(options.first())
                        .map(|option| option.value.clone())
                });
                ElicitationFieldKind::SingleSelect { options, default }
            }
        }
        "array" => {
            let items = object(
                schema
                    .get("items")
                    .context("multi-select field has no items schema")?,
                "multi-select items",
            )?;
            let options = parse_options(items, "anyOf").or_else(|_| parse_enum_options(items))?;
            ensure!(!options.is_empty(), "multi-select field has no options");
            let default = optional_string_array(schema, "default")?.unwrap_or_else(|| {
                recommended_options(&options)
                    .map(|option| option.value.clone())
                    .collect()
            });
            ElicitationFieldKind::MultiSelect {
                options,
                default,
                min_items: optional_usize(schema, "minItems")?,
                max_items: optional_usize(schema, "maxItems")?,
            }
        }
        "boolean" => ElicitationFieldKind::Boolean {
            default: optional_bool(schema, "default")?,
        },
        "integer" => ElicitationFieldKind::Integer {
            default: optional_i64(schema, "default")?,
            minimum: optional_i64(schema, "minimum")?,
            maximum: optional_i64(schema, "maximum")?,
        },
        "number" => ElicitationFieldKind::Number {
            default: optional_f64(schema, "default")?,
            minimum: optional_f64(schema, "minimum")?,
            maximum: optional_f64(schema, "maximum")?,
        },
        other => bail!("field {field_id:?} has unsupported type {other:?}"),
    };
    Ok(ElicitationField {
        id: field_id.to_owned(),
        title,
        description,
        required,
        secret,
        custom_answer_for,
        custom_answer_option,
        kind,
    })
}

/// Antigravity's `ask_question` emits optional select fields `q1`, `q2`, ...
/// paired with `q1_other`, `q2_other`, ... (`title: "Other"`,
/// `description: "Optional free-form answer to: <question>"`) without `_meta`
/// markers. Pair each such companion as an [`CompanionRole::Alternative`] of
/// its select so every surface presents the choices and free-form write-in on
/// one page, matching Codex.
fn pair_antigravity_companions(fields: &mut [ElicitationField]) {
    const ANTIGRAVITY_OTHER_DESCRIPTION_PREFIX: &str = "Optional free-form answer to: ";

    let already_paired: BTreeSet<String> = fields
        .iter()
        .filter_map(|field| field.custom_answer_for.clone())
        .collect();
    let eligible_selects: BTreeSet<String> = fields
        .iter()
        .filter(|field| {
            !field.required
                && is_antigravity_question_id(&field.id)
                && matches!(
                    field.kind,
                    ElicitationFieldKind::SingleSelect { .. }
                        | ElicitationFieldKind::MultiSelect { .. }
                )
                && !already_paired.contains(&field.id)
        })
        .map(|field| field.id.clone())
        .collect();
    if eligible_selects.is_empty() {
        return;
    }
    for field in fields.iter_mut() {
        if field.required
            || field.custom_answer_for.is_some()
            || !matches!(field.kind, ElicitationFieldKind::Text { .. })
            || field.title != "Other"
            || !field.description.as_deref().is_some_and(|description| {
                description.starts_with(ANTIGRAVITY_OTHER_DESCRIPTION_PREFIX)
            })
        {
            continue;
        }
        let Some(parent_id) = field.id.strip_suffix("_other") else {
            continue;
        };
        if eligible_selects.contains(parent_id) {
            field.custom_answer_for = Some(parent_id.to_owned());
        }
    }
}

fn is_antigravity_question_id(id: &str) -> bool {
    let Some(digits) = id.strip_prefix('q') else {
        return false;
    };
    !digits.is_empty()
        && !digits.starts_with('0')
        && digits.bytes().all(|byte| byte.is_ascii_digit())
}

/// Options labelled "(Recommended)", the way Claude's AskUserQuestion marks
/// the answer it suggests. A select with no default of its own starts with
/// these picked. A single-select with none of them starts with its first
/// option picked, so every question of a form starts the same way.
fn recommended_options(options: &[ElicitationOption]) -> impl Iterator<Item = &ElicitationOption> {
    options.iter().filter(|option| {
        option
            .title
            .trim_end()
            .to_lowercase()
            .ends_with("(recommended)")
    })
}

fn parse_string_options(schema: &Map<String, Value>) -> Result<Vec<ElicitationOption>> {
    if schema.contains_key("oneOf") {
        parse_options(schema, "oneOf")
    } else if schema.contains_key("enum") {
        parse_enum_options(schema)
    } else {
        Ok(Vec::new())
    }
}

fn parse_options(schema: &Map<String, Value>, key: &str) -> Result<Vec<ElicitationOption>> {
    let values = schema
        .get(key)
        .and_then(Value::as_array)
        .with_context(|| format!("{key} must be an array"))?;
    ensure!(values.len() <= MAX_OPTIONS, "{key} has too many options");
    values
        .iter()
        .map(|value| {
            let option = object(value, "elicitation option")?;
            let value = string(option, "const")?.to_owned();
            let title = optional_text(option, "title")?.unwrap_or_else(|| value.clone());
            let description = optional_text(option, "description")?;
            // claude-agent-acp puts the preview text under its
            // AskUserQuestion key; muse-acp sends `{content, format}` under
            // `_meta.muse.preview`, and the content is the text to show.
            let meta = option.get("_meta").and_then(Value::as_object);
            let preview = meta
                .and_then(|meta| meta.get("_claude/askUserQuestionOption"))
                .and_then(|claude| claude.get("preview"))
                .or_else(|| {
                    meta.and_then(|meta| meta.get("muse"))
                        .and_then(|muse| muse.get("preview"))
                        .and_then(|preview| preview.get("content"))
                })
                .and_then(Value::as_str)
                .map(str::to_owned);
            if let Some(preview) = &preview {
                ensure_text(preview, "elicitation option preview")?;
            }
            Ok(ElicitationOption {
                value,
                title,
                description,
                preview,
            })
        })
        .collect()
}

fn parse_enum_options(schema: &Map<String, Value>) -> Result<Vec<ElicitationOption>> {
    let values = schema
        .get("enum")
        .and_then(Value::as_array)
        .context("enum must be an array")?;
    ensure!(values.len() <= MAX_OPTIONS, "enum has too many options");
    values
        .iter()
        .map(|value| {
            let value = value
                .as_str()
                .context("elicitation enum values must be strings")?
                .to_owned();
            Ok(ElicitationOption {
                title: value.clone(),
                value,
                description: None,
                preview: None,
            })
        })
        .collect()
}

fn object<'a>(value: &'a Value, what: &str) -> Result<&'a Map<String, Value>> {
    value
        .as_object()
        .with_context(|| format!("{what} must be an object"))
}

fn string<'a>(object: &'a Map<String, Value>, key: &str) -> Result<&'a str> {
    object
        .get(key)
        .and_then(Value::as_str)
        .with_context(|| format!("{key} must be a string"))
}

fn ensure_text(value: &str, what: &str) -> Result<()> {
    ensure!(value.len() <= MAX_TEXT_BYTES, "{what} is too long");
    Ok(())
}

fn optional_text(object: &Map<String, Value>, key: &str) -> Result<Option<String>> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(Value::String(value)) => {
            ensure_text(value, key)?;
            Ok(Some(value.clone()))
        }
        Some(_) => bail!("{key} must be a string"),
    }
}

fn optional_usize(object: &Map<String, Value>, key: &str) -> Result<Option<usize>> {
    optional_u64(object, key)?
        .map(|value| usize::try_from(value).context("numeric constraint does not fit usize"))
        .transpose()
}

fn optional_u64(object: &Map<String, Value>, key: &str) -> Result<Option<u64>> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => value
            .as_u64()
            .with_context(|| format!("{key} must be a non-negative integer"))
            .map(Some),
    }
}

fn optional_i64(object: &Map<String, Value>, key: &str) -> Result<Option<i64>> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => value
            .as_i64()
            .with_context(|| format!("{key} must be an integer"))
            .map(Some),
    }
}

fn optional_f64(object: &Map<String, Value>, key: &str) -> Result<Option<f64>> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => {
            let value = value
                .as_f64()
                .with_context(|| format!("{key} must be a number"))?;
            ensure!(value.is_finite(), "{key} must be finite");
            Ok(Some(value))
        }
    }
}

fn optional_bool(object: &Map<String, Value>, key: &str) -> Result<Option<bool>> {
    match object.get(key) {
        None | Some(Value::Null) => Ok(None),
        Some(value) => value
            .as_bool()
            .with_context(|| format!("{key} must be a boolean"))
            .map(Some),
    }
}

fn optional_string_array(object: &Map<String, Value>, key: &str) -> Result<Option<Vec<String>>> {
    let Some(value) = object.get(key) else {
        return Ok(None);
    };
    if value.is_null() {
        return Ok(None);
    }
    let values = value
        .as_array()
        .with_context(|| format!("{key} must be an array"))?;
    values
        .iter()
        .map(|value| {
            value
                .as_str()
                .with_context(|| format!("{key} entries must be strings"))
                .map(str::to_owned)
        })
        .collect::<Result<Vec<_>>>()
        .map(Some)
}

fn string_set(value: Option<&Value>, what: &str) -> Result<BTreeSet<String>> {
    let Some(value) = value else {
        return Ok(BTreeSet::new());
    };
    value
        .as_array()
        .with_context(|| format!("{what} must be an array"))?
        .iter()
        .map(|value| {
            value
                .as_str()
                .with_context(|| format!("{what} entries must be strings"))
                .map(str::to_owned)
        })
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    // Hard-won: dc436f0c: Claude bridge 0.84 moved Other-answer fields and Mjolnir lost their pairing
    #[test]
    fn parses_claude_choices_preview_and_custom_answer_marker() {
        let request = ElicitationRequest::from_acp_params(
            "elicit-1",
            json!({
                "sessionId": "session-1",
                "toolCallId": "tool-1",
                "mode": "form",
                "message": "Which architecture?",
                "requestedSchema": {
                    "type": "object",
                    "properties": {
                        "question_0": {
                            "type": "string",
                            "title": "CI architecture",
                            "oneOf": [{
                                "const": "reusable",
                                "title": "Reusable workflow",
                                "description": "Thin callers",
                                "_meta": {"_claude/askUserQuestionOption": {"preview": "ci.yml -> reusable"}}
                            }]
                        },
                        // claude-agent-acp 0.90.0 marks the companion of an
                        // Air client under both keys; Mjolnir reads the Air one.
                        "question_0_custom": {
                            "type": "string",
                            "title": "Other",
                            "_meta": {
                                "_askUserQuestionCustomAnswer": {
                                    "questionId": "question_0",
                                    "isCustomAnswer": true
                                },
                                "jetbrains": {"air": {"version": 1, "customAnswer": {
                                    "questionId": "question_0",
                                    "isCustomAnswer": true
                                }}}
                            }
                        }
                    }
                }
            }),
        )
        .unwrap();
        assert_eq!(request.message, "Which architecture?");
        let ElicitationFieldKind::SingleSelect { options, .. } = &request.fields[0].kind else {
            panic!("expected single-select field");
        };
        assert_eq!(options[0].description.as_deref(), Some("Thin callers"));
        assert_eq!(options[0].preview.as_deref(), Some("ci.yml -> reusable"));
        assert_eq!(
            request.fields[1].custom_answer_for.as_deref(),
            Some("question_0")
        );
        // Claude's "Other" goes beside a pick, or answers on its own.
        assert_eq!(request.fields[1].companion_role(), CompanionRole::Alongside);
    }

    #[test]
    fn a_select_without_a_default_defaults_to_its_recommended_or_first_option() {
        let request = ElicitationRequest::from_acp_params(
            "elicit-recommended",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "Choose",
                "requestedSchema": {
                    "type": "object",
                    "properties": {
                        "recommended": {
                            "type": "string",
                            "oneOf": [
                                {"const": "drop", "title": "Drop it"},
                                {"const": "keep", "title": "Keep it (Recommended)"}
                            ]
                        },
                        "own_default": {
                            "type": "string",
                            "default": "drop",
                            "oneOf": [
                                {"const": "keep", "title": "Keep it (recommended)"},
                                {"const": "drop", "title": "Drop it"}
                            ]
                        },
                        "unmarked": {
                            "type": "string",
                            "oneOf": [
                                {"const": "keep", "title": "Keep it"},
                                {"const": "drop", "title": "Drop it"}
                            ]
                        },
                        "targets": {
                            "type": "array",
                            "items": {"anyOf": [
                                {"const": "linux", "title": "linux"},
                                {"const": "macos", "title": "macos (Recommended)"}
                            ]}
                        }
                    }
                }
            }),
        )
        .unwrap();
        let single_default = |id: &str| {
            let field = request.fields.iter().find(|field| field.id == id).unwrap();
            let ElicitationFieldKind::SingleSelect { default, .. } = &field.kind else {
                panic!("expected single-select field");
            };
            default.clone()
        };
        assert_eq!(single_default("recommended").as_deref(), Some("keep"));
        assert_eq!(single_default("own_default").as_deref(), Some("drop"));
        assert_eq!(single_default("unmarked").as_deref(), Some("keep"));
        let targets = request.fields.iter().find(|field| field.id == "targets");
        let Some(ElicitationField {
            kind: ElicitationFieldKind::MultiSelect { default, .. },
            ..
        }) = targets
        else {
            panic!("expected multi-select field");
        };
        assert_eq!(default, &["macos"]);
    }

    #[test]
    fn parses_codex_secret_other_field() {
        let request = ElicitationRequest::from_acp_params(
            "elicit-2",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "Input requested",
                "requestedSchema": {
                    "properties": {
                        "token__other": {
                            "type": "string",
                            "_meta": {"codex": {
                                "questionId": "token",
                                "role": "user_note",
                                "isSecret": true
                            }}
                        }
                    }
                }
            }),
        )
        .unwrap();
        assert!(request.fields[0].secret);
        assert_eq!(
            request.fields[0].custom_answer_for.as_deref(),
            Some("token")
        );
    }

    // Hard-won: #1312: a required Codex question answered in its note reached the harness without its own field
    #[test]
    fn pairs_codex_user_note_with_its_question() {
        // The form @brokkai/codex-acp 1.13.7 sends an Air client for a
        // question that accepts an answer outside its listed options: no
        // "None of the above" choice, and Air markers on the note.
        let request = ElicitationRequest::from_acp_params(
            "elicit-note",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "Codex needs your input to continue.",
                "requestedSchema": {
                    "type": "object",
                    "required": ["scope"],
                    "properties": {
                        "scope": {
                            "type": "string",
                            "title": "Which scope?",
                            "description": "Scope",
                            "oneOf": [
                                {"const": "Narrow", "title": "Narrow"},
                                {"const": "Wide", "title": "Wide"}
                            ],
                            "_meta": {"codex": {"isOther": true, "isSecret": false}}
                        },
                        "scope_note": {
                            "type": "string",
                            "title": "Additional answer or note",
                            "_meta": {
                                "codex": {
                                    "questionId": "scope",
                                    "role": "user_note",
                                    "isSecret": false
                                },
                                "_askUserQuestionCustomAnswer": true,
                                "jetbrains": {"air": {"version": 1, "customAnswer": true}}
                            }
                        }
                    }
                }
            }),
        )
        .unwrap();
        let note = request
            .fields
            .iter()
            .find(|field| field.id == "scope_note")
            .unwrap();
        assert_eq!(note.custom_answer_for.as_deref(), Some("scope"));
        assert_eq!(note.custom_answer_option, None);
        let answer = |pairs: &[(&str, &str)]| ElicitationResponse::Accept {
            content: pairs
                .iter()
                .map(|(id, value)| {
                    (
                        (*id).to_owned(),
                        ElicitationValue::String((*value).to_owned()),
                    )
                })
                .collect(),
        };
        // An answer written in the note is the question's own answer. The
        // harness gets it in the question field, where codex-acp reads an Air
        // client's typed answer, so the required field is never missing.
        let normalized = request
            .harness_response(answer(&[("scope_note", "Only the parser")]))
            .unwrap();
        assert_eq!(normalized, answer(&[("scope", "Only the parser")]));
        let answers = request.trusted_answers(&normalized);
        let [entered] = answers.as_slice() else {
            panic!("expected one typed answer")
        };
        assert!(!entered.selected_option);
        assert_eq!(entered.value, "Only the parser");
        assert!(entered.option_label.is_none());

        let input = crate::guardian::TrustedUserInput::from_elicitation(
            "elicitation:1:typed-answer".into(),
            &request.id,
            Some(&request),
            "accept",
            None,
            None,
            Some(&answers),
        )
        .unwrap();
        let review: crate::guardian::GuardianReviewRequest = serde_json::from_value(json!({
            "request_id": "review", "harness": "codex", "session_id": "forms",
            "tool_call_id": "tool", "action": {}, "user_instructions": [],
            "user_instructions_omitted": false, "transcript": "", "trusted_user_inputs": [input],
        }))
        .unwrap();
        let prompt = review.request_text_tool_free();
        assert!(prompt.contains(r#"Human entered value: "Only the parser""#));
        assert!(!prompt.contains("Human selected option shown on screen"));
        // The note is an alternative to a pick, never beside one: codex-acp's
        // async question path reads a note in place of the pick, so sending
        // both would lose the pick.
        assert_eq!(note.companion_role(), CompanionRole::Alternative);
        assert!(
            request
                .validate_response(&answer(&[
                    ("scope", "Narrow"),
                    ("scope_note", "Parser first")
                ]))
                .is_err()
        );
        // Neither a pick nor text leaves the required question unanswered,
        // and a submitted pick must still be an offered option.
        assert!(
            request
                .validate_response(&answer(&[("scope_note", "  ")]))
                .is_err()
        );
        assert!(
            request
                .validate_response(&answer(&[("scope", "Only the parser")]))
                .is_err()
        );
    }

    #[test]
    fn pairs_antigravity_other_fields_and_preserves_write_in_key() {
        let request = ElicitationRequest::from_acp_params(
            "elicit-agy",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "The agent has 3 questions.",
                "requestedSchema": {
                    "type": "object",
                    "properties": {
                        "q1": {
                            "type": "string",
                            "title": "Which database?",
                            "oneOf": [
                                {"const": "opt_pg", "title": "PostgreSQL"},
                                {"const": "opt_sqlite", "title": "SQLite"}
                            ]
                        },
                        "q1_other": {
                            "type": "string",
                            "title": "Other",
                            "description": "Optional free-form answer to: Which database?"
                        },
                        "q2": {
                            "type": "array",
                            "title": "Which targets?",
                            "items": {
                                "anyOf": [
                                    {"const": "t_linux", "title": "Linux"},
                                    {"const": "t_macos", "title": "macOS"}
                                ]
                            }
                        },
                        "q2_other": {
                            "type": "string",
                            "title": "Other",
                            "description": "Optional free-form answer to: Which targets?"
                        },
                        "q3_other": {
                            "type": "string",
                            "title": "Any extra notes?"
                        }
                    }
                }
            }),
        )
        .unwrap();

        let field = |id: &str| request.fields.iter().find(|f| f.id == id).unwrap();
        assert_eq!(field("q1_other").custom_answer_for.as_deref(), Some("q1"));
        assert_eq!(
            field("q1_other").companion_role(),
            CompanionRole::Alternative
        );
        assert_eq!(field("q2_other").custom_answer_for.as_deref(), Some("q2"));
        assert_eq!(
            field("q2_other").companion_role(),
            CompanionRole::Alternative
        );
        assert_eq!(field("q3_other").custom_answer_for, None);

        // Antigravity filters `qN` strictly against option IDs and reads
        // write-ins only from `qN_other`, so free-form answers must stay under
        // `qN_other` instead of being moved into `qN`.
        let write_in = accept(vec![
            ("q1_other", ElicitationValue::String("DuckDB".into())),
            ("q2_other", ElicitationValue::String("FreeBSD".into())),
        ]);
        assert_eq!(
            request.harness_response(write_in.clone()),
            Ok(write_in.clone())
        );

        let reply = request.reply_text(&write_in);
        assert!(reply.contains("Which database?: DuckDB"), "{reply}");
        assert!(reply.contains("Which targets?: FreeBSD"), "{reply}");

        let trusted = request.trusted_answers(&write_in);
        assert_eq!(trusted.len(), 2);
        assert_eq!(trusted[0].field_label, "Which database?");
        assert!(!trusted[0].selected_option);
        assert_eq!(trusted[0].value, "DuckDB");
        assert!(trusted[0].option_label.is_none());

        // Prefilled picks remain valid on their own, while combining a pick
        // with its alternative or stuffing custom text into `q1` is rejected.
        let picked = accept(vec![
            ("q1", ElicitationValue::String("opt_pg".into())),
            (
                "q2",
                ElicitationValue::StringArray(vec!["t_linux".into(), "t_macos".into()]),
            ),
        ]);
        assert_eq!(request.harness_response(picked.clone()), Ok(picked));
        assert!(
            request
                .validate_response(&accept(vec![
                    ("q1", ElicitationValue::String("opt_pg".into())),
                    ("q1_other", ElicitationValue::String("DuckDB".into())),
                ]))
                .is_err()
        );
        assert!(
            request
                .validate_response(&accept(vec![(
                    "q1",
                    ElicitationValue::String("DuckDB".into())
                )]))
                .is_err()
        );
    }

    #[test]
    fn does_not_pair_unrelated_other_fields_without_antigravity_shape() {
        let request = ElicitationRequest::from_acp_params(
            "elicit-unrelated",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "Custom form",
                "requestedSchema": {
                    "type": "object",
                    "required": ["q2"],
                    "properties": {
                        "q0": {
                            "type": "string",
                            "oneOf": [{"const": "a", "title": "A"}]
                        },
                        "q0_other": {
                            "type": "string",
                            "title": "Other",
                            "description": "Optional free-form answer to: Q0"
                        },
                        "q1": {
                            "type": "string",
                            "oneOf": [{"const": "a", "title": "A"}]
                        },
                        "q1_other": {
                            "type": "string",
                            "title": "Notes",
                            "description": "Additional context"
                        },
                        "q2": {
                            "type": "string",
                            "oneOf": [{"const": "a", "title": "A"}]
                        },
                        "q2_other": {
                            "type": "string",
                            "title": "Other",
                            "description": "Optional free-form answer to: Q2"
                        }
                    }
                }
            }),
        )
        .unwrap();

        for id in ["q0_other", "q1_other", "q2_other"] {
            let field = request.fields.iter().find(|f| f.id == id).unwrap();
            assert_eq!(field.custom_answer_for, None, "{id} should not be paired");
        }
    }

    // Hard-won: #1312: plan-review feedback alone was forwarded as the plan decision
    #[test]
    fn plan_review_feedback_never_stands_in_for_its_decision() {
        use crate::acp::{PLAN_REVIEW_ACTION, PLAN_REVIEW_FEEDBACK, normalized_plan_review};
        let review = normalized_plan_review("plan-review-1".into(), &json!({"plan": "1. Do it"}));
        let answer = |pairs: &[(&str, &str)]| ElicitationResponse::Accept {
            content: pairs
                .iter()
                .map(|(id, value)| {
                    (
                        (*id).to_owned(),
                        ElicitationValue::String((*value).to_owned()),
                    )
                })
                .collect(),
        };
        assert_eq!(
            review.harness_response(answer(&[(PLAN_REVIEW_FEEDBACK, "tighten step 3")])),
            Err("Decision is required".to_owned())
        );
        let revise = answer(&[
            (PLAN_REVIEW_ACTION, "revise"),
            (PLAN_REVIEW_FEEDBACK, "tighten step 3"),
        ]);
        assert_eq!(review.harness_response(revise.clone()), Ok(revise));
    }

    fn numeric_request() -> ElicitationRequest {
        ElicitationRequest::from_acp_params(
            "elicit-3",
            json!({
                "sessionId": "session-1",
                "mode": "form",
                "message": "Size the run",
                "requestedSchema": {
                    "type": "object",
                    "required": ["workers"],
                    "properties": {
                        "workers": {"type": "integer", "minimum": 1, "maximum": 8},
                        "ratio": {"type": "number", "minimum": 0.0, "maximum": 1.0},
                        "targets": {
                            "type": "array",
                            "minItems": 1,
                            "maxItems": 2,
                            "items": {"enum": ["linux", "macos", "windows"]}
                        }
                    }
                }
            }),
        )
        .unwrap()
    }

    fn accept(pairs: Vec<(&str, ElicitationValue)>) -> ElicitationResponse {
        ElicitationResponse::Accept {
            content: pairs
                .into_iter()
                .map(|(id, value)| (id.to_owned(), value))
                .collect(),
        }
    }

    #[test]
    fn answers_must_satisfy_the_requested_schema() {
        let request = numeric_request();
        assert!(
            request
                .validate_response(&accept(vec![("workers", ElicitationValue::Integer(4))]))
                .is_ok()
        );
        // A whole number for a `number` field decodes as an integer, so both
        // shapes have to reach the range check rather than the type error.
        assert!(
            request
                .validate_response(&accept(vec![
                    ("workers", ElicitationValue::Integer(4)),
                    ("ratio", ElicitationValue::Integer(1)),
                ]))
                .is_ok()
        );
        assert!(
            request
                .validate_response(&accept(vec![
                    ("workers", ElicitationValue::Integer(4)),
                    ("ratio", ElicitationValue::Number(1.5)),
                ]))
                .is_err()
        );
        assert!(
            request
                .validate_response(&accept(vec![("workers", ElicitationValue::Integer(9))]))
                .is_err()
        );
        assert!(
            request
                .validate_response(&accept(vec![(
                    "workers",
                    ElicitationValue::String("four".into())
                )]))
                .is_err()
        );
        // Required means required; declining and cancelling carry no content.
        assert!(request.validate_response(&accept(Vec::new())).is_err());
        assert!(
            request
                .validate_response(&ElicitationResponse::Decline)
                .is_ok()
        );
        assert!(
            request
                .validate_response(&ElicitationResponse::Cancel)
                .is_ok()
        );
    }

    #[test]
    fn multi_select_answers_honour_membership_and_item_counts() {
        let request = numeric_request();
        let with_targets = |values: Vec<&str>| {
            accept(vec![
                ("workers", ElicitationValue::Integer(2)),
                (
                    "targets",
                    ElicitationValue::StringArray(values.into_iter().map(str::to_owned).collect()),
                ),
            ])
        };
        assert!(
            request
                .validate_response(&with_targets(vec!["linux"]))
                .is_ok()
        );
        assert!(
            request
                .validate_response(&with_targets(vec!["linux", "macos", "windows"]))
                .is_err()
        );
        assert!(
            request
                .validate_response(&with_targets(Vec::new()))
                .is_err()
        );
        assert!(
            request
                .validate_response(&with_targets(vec!["plan9"]))
                .is_err()
        );
    }
}
