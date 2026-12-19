import messageQuestions from "../../../go/internal/core/data/activity/message_relevance.json" with { type: "json" };
import messageQuestionsV2 from "../../../go/internal/core/data/activity/message_relevance_v2.json" with { type: "json" };
import eotQuestions from "../../../go/internal/core/data/activity/eot_glide_questions.json" with { type: "json" };
import { glide } from "./glide.ts";
import handbackQuestions from "../../../go/internal/core/data/activity/handback_questions.json" with { type: "json" };
import { continuationRequestV2, continuationAnswersV2, continuationQuestionsV2, continuationRequest, continuationAnswers, continuationQuestions, type ContinuationEvidence } from "./continuation.ts";
import questionsV1 from "./verdict_questions_v1.json" with { type: "json" };
import questionsV2 from "./verdict_questions_v2.json" with { type: "json" };
import questionsV3 from "./verdict_questions_v3.json" with { type: "json" };
import questionsV4 from "./verdict_questions_v4.json" with { type: "json" };
import questionsV5 from "./verdict_questions_v5.json" with { type: "json" };
import questionsV6 from "./verdict_questions_v6.json" with { type: "json" };
import questions from "./verdict_questions.json" with { type: "json" };
import { questionLocatorRequest, questionLocatorAnswers, questionLocatorQuestions, type QuestionLocatorRequest } from "./question-locator.ts";
import { afkQuestionGlideQuestions, afkQuestionGlideProbabilities } from "./afk-question-glide.ts";
import { questionLocatorGlideQuestions, questionLocatorGlideProbabilities } from "./question-locator-glide.ts";
import { afkQuestionRequest, afkQuestionAnswers, afkQuestionQuestions, type AfkQuestionRequest } from "./afk-question.ts";

export interface Env {
  TYPESAFE_API_KEY: string;
  FASTINO_API_KEY?: string;
  TURN_RATE_LIMITER: RateLimit;
  CONTINUATION_RATE_LIMITER?: RateLimit;
}

const UPSTREAM = "https://api.typesafe.ai/v1/systemone";
const MAX_BODY_BYTES = 64 * 1024;
// GLiDE documents 65,536 tokens per question (docs.fastino.ai, GLiDE API
// notes). Four UTF-8 bytes per token gives a conservative 256 KiB request
// body bound; tokenization is provider-owned, so this is a transport bound.
const GLIDE_BODY_BYTES = 65_536 * 4;
const UPSTREAM_TIMEOUT_MS = 8_000;
const encoder = new TextEncoder();

interface TurnEvidence {
  harness: string;
  phase: "running" | "replied";
  silent_for_s: number;
  tools_in_flight: { title: string; running_s: number }[];
  recent_tools: string[];
  background_commands: number;
  queued_commands: number;
  user_prompt_tail: string;
  assistant_text_tail: string;
}

type TurnEvidenceV2 = Omit<TurnEvidence, "recent_tools"> & { transcript_summary: string };
type TurnEvidenceV4 = TurnEvidenceV2 & { completion?: {
  stop_reason: string;
  diagnostic: { message: string; code?: string; http_status?: number; reset_at?: string } | null;
} };

type TurnEvidenceV6 = TurnEvidenceV4 & {
  background?: { id: string; command: string; started_s_ago: number }[];
  final_tool_calls?: { name: string; status: string }[];
};

// v6 adds background process evidence, so Jev can judge whether anyone still
// depends on those commands (the `background` question).
function evidenceV6(value: unknown): value is TurnEvidenceV6 {
  return evidenceV6Shape(value, true);
}

function evidenceV6Shape(value: unknown, bounded: boolean): value is TurnEvidenceV6 {
  const text = bounded ? boundedText : stringShape;
  if (!object(value)) return false;
  const { background, final_tool_calls, ...ordinary } = value;
  if (!evidenceV5Shape(ordinary, bounded)) return false;
  if (final_tool_calls !== undefined && !(Array.isArray(final_tool_calls) && final_tool_calls.length <= 16
    && final_tool_calls.every(item => object(item) && Object.keys(item).length === 2
      && text(item.name, 128) && text(item.status, 32)))) return false;
  if (background === undefined) return true;
  return Array.isArray(background) && background.length <= 16
    && background.every(item => object(item) && Object.keys(item).length === 3
      && text(item.id, 256) && text(item.command, 128) && count(item.started_s_ago));
}

function answersV6(value: unknown): Record<string, unknown> | null {
  return answersWithQuestions(value, questionsV6, ["background"]);
}

function answersV7(value: unknown): Record<string, unknown> | null {
  return answersWithQuestions(value, questions, ["background"]);
}

function answersWithQuestions(
  value: unknown,
  questionSet: Record<string, { criteria: Record<string, unknown> }>,
  optionalAnswers: readonly string[],
): Record<string, unknown> | null {
  const result = answersV5(value);
  if (!result || !object(value) || !object(value.answers)) return null;
  // These routes validate only distributions present in their frozen question set.
  for (const [key, question] of Object.entries(questionSet)) {
    const answer = value.answers[key];
    if (optionalAnswers.includes(key) && (answer === undefined || answer === null)) continue;
    const allowed = Object.keys(question.criteria);
    if (!object(answer) || answer.type !== "choice" || typeof answer.choice !== "string"
      || !allowed.includes(answer.choice) || !probability(answer.confidence)
      || !object(answer.probabilities)) return null;
    const scores = answer.probabilities;
    if (Object.keys(scores).length !== allowed.length || !allowed.every(k => probability(scores[k]))) return null;
    const values = Object.values(scores) as number[];
    const winner = scores[answer.choice] as number;
    // The provider rounds each probability independently to hundredths.
    if (Math.abs(values.reduce((a, b) => a + b, 0) - 1) > 0.005 * allowed.length + 1e-12
      || values.some(p => p > winner + 1e-12)) return null;
    result[key] = { type: "choice", choice: answer.choice, confidence: answer.confidence, probabilities: scores };
  }
  return result;
}

function evidenceV5(value: unknown): value is TurnEvidenceV4 {
  return evidenceV5Shape(value, true);
}

function evidenceV5Shape(value: unknown, bounded: boolean): value is TurnEvidenceV4 {
  const text = bounded ? boundedText : stringShape;
  if (!object(value)) return false;
  const { authorization, ...ordinary } = value;
  if (!evidenceV4Shape(ordinary, bounded) || (ordinary.phase === "replied" && !ordinary.completion)) return false;
  if (authorization === undefined) return true;
  if (!object(authorization) || typeof authorization.authorization_complete !== "boolean"
    || typeof authorization.assistant_history_omitted !== "boolean"
    || typeof authorization.final_reply_omitted !== "boolean"
    || Object.keys(authorization).some(k => !["messages", "authorization_complete", "assistant_history_omitted", "open_assistant_id", "final_reply_omitted"].includes(k))
    || !(authorization.open_assistant_id === null || text(authorization.open_assistant_id, 256))
    || !Array.isArray(authorization.messages) || authorization.messages.length > 256) return false;
  let users = 0, assistants = 0;
  for (const m of authorization.messages) {
    if (!object(m) || !text(m.id, 256) || typeof m.text !== "string"
      || Object.keys(m).some(k => !["id", "role", "text"].includes(k))) return false;
    if (m.role === "user") users += encoder.encode(m.text).length;
    else if (m.role === "assistant") assistants += encoder.encode(m.text).length;
    else return false;
  }
  return !bounded || (users <= 32 * 1024 && assistants <= 16 * 1024);
}

function answersV5(value: unknown): Record<string, unknown> | null {
  if (!object(value) || !object(value.answers)) return null;
  const choices: Record<string, string[]> = {
    failure: ["none", "transient_provider", "quota", "other", "unclear"],
    input: ["none", "redundant_request", "required", "unclear"],
    work: ["finished", "authorized_unfinished", "waiting", "unclear"],
  };
  const result: Record<string, unknown> = {};
  for (const [key, allowed] of Object.entries(choices)) {
    const answer = value.answers[key];
    if (!object(answer) || answer.type !== "choice" || typeof answer.choice !== "string"
      || !allowed.includes(answer.choice) || !probability(answer.confidence)) return null;
    result[key] = { type: "choice", choice: answer.choice, confidence: answer.confidence };
  }
  return result;
}

class BodyTooLarge extends Error {}
class UpstreamDeadline extends Error {}

function object(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === "object" && !Array.isArray(value);
}

const text = boundedText;

// GLiDE uses the overall transport bound and the provider's token refusal.
// Reuse the evidence shape checks while omitting legacy per-field byte limits.
function stringShape(value: unknown, _limit: number): value is string {
  return typeof value === "string";
}

function glideEvidence(value: unknown): value is TurnEvidenceV6 {
  return evidenceV6Shape(value, false);
}

function boundedText(value: unknown, limit: number): value is string {
  return typeof value === "string" && encoder.encode(value).length <= limit;
}

function count(value: unknown): value is number {
  return typeof value === "number" && Number.isSafeInteger(value) && value >= 0;
}

function probability(value: unknown): value is number {
  return typeof value === "number" && Number.isFinite(value) && value >= 0 && value <= 1;
}

function evidence(value: unknown): value is TurnEvidence {
  return evidenceShape(value, true);
}

function evidenceShape(value: unknown, bounded: boolean): value is TurnEvidence {
  const text = bounded ? boundedText : stringShape;
  if (!object(value)) return false;
  const fields = [
    "harness", "phase", "silent_for_s", "tools_in_flight", "recent_tools",
    "background_commands", "queued_commands", "user_prompt_tail", "assistant_text_tail",
  ];
  if (Object.keys(value).length !== fields.length || !fields.every(key => key in value)) return false;
  return text(value.harness, 64) && /^[a-z][a-z0-9-]*$/.test(value.harness)
    && (value.phase === "running" || value.phase === "replied")
    && count(value.silent_for_s) && count(value.background_commands) && count(value.queued_commands)
    && text(value.user_prompt_tail, 1024) && text(value.assistant_text_tail, 2048)
    && Array.isArray(value.recent_tools) && value.recent_tools.length <= 8
    && value.recent_tools.every(title => text(title, 128))
    && Array.isArray(value.tools_in_flight) && value.tools_in_flight.length <= 16
    && value.tools_in_flight.every(tool => object(tool)
      && Object.keys(tool).length === 2 && text(tool.title, 128) && count(tool.running_s));
}

function evidenceV2(value: unknown): value is TurnEvidenceV2 {
  return evidenceV2Shape(value, true);
}

function evidenceV2Shape(value: unknown, bounded: boolean): value is TurnEvidenceV2 {
  const text = bounded ? boundedText : stringShape;
  if (!object(value) || !("transcript_summary" in value) || "recent_tools" in value
    || !text(value.transcript_summary, 48 * 1024)) return false;
  const { transcript_summary: _summary, ...rest } = value;
  return evidenceShape({ ...rest, recent_tools: [] }, bounded);
}

function evidenceV4(value: unknown): value is TurnEvidenceV4 {
  return evidenceV4Shape(value, true);
}

function evidenceV4Shape(value: unknown, bounded: boolean): value is TurnEvidenceV4 {
  const text = bounded ? boundedText : stringShape;
  if (!object(value)) return false;
  const { completion, ...ordinary } = value;
  if (!evidenceV2Shape(ordinary, bounded)) return false;
  if (completion === undefined) return true;
  if (value.phase !== "replied" || !object(completion)
    || Object.keys(completion).length !== 2
    || !text(completion.stop_reason, 128)
    || !completion.stop_reason) return false;
  const diagnostic = completion.diagnostic;
  if (diagnostic === null) return true;
  if (!object(diagnostic)) return false;
  const allowed = ["message", "code", "http_status", "reset_at"];
  return Object.keys(diagnostic).every(key => allowed.includes(key))
    && text(diagnostic.message, 4096)
    && (diagnostic.code === undefined || text(diagnostic.code, 128))
    && (diagnostic.http_status === undefined || (count(diagnostic.http_status) && diagnostic.http_status <= 599))
    && (diagnostic.reset_at === undefined || text(diagnostic.reset_at, 256));
}

function answers(value: unknown): Record<string, unknown> | undefined {
  if (!object(value) || !object(value.answers)) return;
  const waiting = value.answers.waiting_on;
  const asked = value.answers.asked_question;
  if (!object(waiting) || !object(asked)
    || waiting.type !== "choice" || !text(waiting.choice, 64)
    || !probability(waiting.confidence) || asked.type !== "noul" || !probability(asked.noul)) return;
  // Return only the fields consumed by mj; provider diagnostics never cross the proxy.
  return {
    waiting_on: { type: "choice", choice: waiting.choice, confidence: waiting.confidence },
    asked_question: { type: "noul", noul: asked.noul },
  };
}

function answersV3(value: unknown): Record<string, unknown> | undefined {
  if (!object(value) || !object(value.answers)) return;
  const work = value.answers.work_state;
  const input = value.answers.needs_user_input;
  if (!object(work) || !object(input)
    || work.type !== "choice" || !text(work.choice, 64)
    || !probability(work.confidence) || input.type !== "noul" || !probability(input.noul)) return;
  return {
    work_state: { type: "choice", choice: work.choice, confidence: work.confidence },
    needs_user_input: { type: "noul", noul: input.noul },
  };
}

function answersV4(value: unknown): Record<string, unknown> | undefined {
  const old = answersV3(value);
  if (!old || !object(value) || !object(value.answers)) return;
  const retry = value.answers.retryable_server_error;
  if (!object(retry) || retry.type !== "noul" || !probability(retry.noul)) return;
  return { ...old, retryable_server_error: { type: "noul", noul: retry.noul } };
}

function json(value: unknown, status = 200, headers: Record<string, string> = {}): Response {
  return new Response(JSON.stringify(value), {
    status,
    headers: { "Content-Type": "application/json", "Cache-Control": "no-store", ...headers },
  });
}

function error(code: string, status: number, headers: Record<string, string> = {}): Response {
  return json({ error: code }, status, headers);
}

async function readBounded(message: Request | Response, limit = MAX_BODY_BYTES): Promise<unknown> {
  const length = message.headers.get("Content-Length");
  if (length !== null && Number(length) > limit) {
    await message.body?.cancel();
    throw new BodyTooLarge();
  }
  if (!message.body) throw new SyntaxError("missing body");
  const reader = message.body.getReader();
  let size = 0;
  const chunks: Uint8Array[] = [];
  try {
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      size += value.byteLength;
      if (size > limit) {
        await reader.cancel();
        throw new BodyTooLarge();
      }
      chunks.push(value);
    }
  } finally {
    reader.releaseLock();
  }
  const body = new Uint8Array(size);
  let offset = 0;
  for (const chunk of chunks) {
    body.set(chunk, offset);
    offset += chunk.byteLength;
  }
  return JSON.parse(new TextDecoder("utf-8", { fatal: true, ignoreBOM: false }).decode(body));
}

async function classify(state: TurnEvidence | TurnEvidenceV2 | TurnEvidenceV4 | TurnEvidenceV6 | ContinuationEvidence | QuestionLocatorRequest | AfkQuestionRequest, key: string, version: 1 | 2 | 3 | 4 | 5 | 6 | 7 = 1, continuationV2 = false): Promise<Response> {
  const abort = new AbortController();
  let timer: ReturnType<typeof setTimeout> | undefined;
  const deadline = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      reject(new UpstreamDeadline());
      abort.abort();
    }, UPSTREAM_TIMEOUT_MS);
  });
  try {
    return await Promise.race([
      deadline,
      (async () => {
        const questionsForState = "current_question" in state ? afkQuestionQuestions
          : "latest_user_message" in state ? questionLocatorQuestions(state)
          : "messages" in state ? (continuationV2 ? continuationQuestionsV2 : continuationQuestions)
              : version === 7 ? questions
                : version === 6 ? questionsV6
                : version === 5 ? questionsV5
                  : version === 4 ? questionsV4
                    : version === 3 ? questionsV3
                      : "transcript_summary" in state ? questionsV2 : questionsV1;
        const upstreamBody = JSON.stringify({ model: "jev-latest", state, questions: questionsForState });
        const upstream = await fetch(UPSTREAM, {
          method: "POST",
          redirect: "manual",
          signal: abort.signal,
          headers: { "Authorization": `Bearer ${key}`, "Content-Type": "application/json" },
          body: upstreamBody,
        });
        if (!upstream.ok) {
          await upstream.body?.cancel();
          return error("upstream_unavailable", 502);
        }
        const body = await readBounded(upstream);
        const result = "current_question" in state ? afkQuestionAnswers(body)
          : "latest_user_message" in state ? questionLocatorAnswers(body, state)
          : "messages" in state ? (continuationV2 ? continuationAnswersV2(body) : continuationAnswers(body))
              : version === 7 ? answersV7(body)
                : version === 6 ? answersV6(body)
                : version === 5 ? answersV5(body)
                  : version === 4 ? answersV4(body)
                    : version === 3 ? answersV3(body) : answers(body);
        return result ? json("current_question" in state || "latest_user_message" in state ? result : { answers: result }) : error("invalid_upstream_response", 502);
      })(),
    ]);
  } catch (cause) {
    return cause instanceof UpstreamDeadline
      ? error("upstream_timeout", 504)
      : error("upstream_failure", 502);
  } finally {
    if (timer !== undefined) clearTimeout(timer);
  }
}

type GlideRequest = (state: unknown, questions: object) => Promise<Response>;

/// GLiDE's handback categories for one report. Provider errors, including
/// backpressure and its Retry-After, pass through without retries.
async function handbackVerdict(state: unknown, classifyGlide: GlideRequest): Promise<Response> {
  const response = await classifyGlide(state, handbackQuestions);
  if (!response.ok) return response;
  try {
    const value: unknown = await response.json();
    const answers = object(value) && object(value.answers) ? value.answers : {};
    const answer = object(answers.handback) ? answers.handback : {};
    const scores = answer.probabilities;
    const allowed = Object.keys(handbackQuestions.handback.criteria);
    if (!object(scores) || Object.keys(scores).length !== allowed.length
      || !allowed.every(k => probability(scores[k]))
      || Math.abs((Object.values(scores) as number[]).reduce((a,b) => a+b,0)-1) > 0.03) return error("invalid_upstream_response", 502);
    return json({ probabilities: scores });
  } catch { return error("invalid_upstream_response", 502); }
}

/// GLiDE's V0 locator question for one worker state. Provider errors, including
/// backpressure and its Retry-After, pass through without retries.
async function questionLocatorGlideVerdict(state: QuestionLocatorRequest, classifyGlide: GlideRequest): Promise<Response> {
  const response = await classifyGlide(state, questionLocatorGlideQuestions(state));
  if (!response.ok) return response;
  try {
    const probabilities = questionLocatorGlideProbabilities(await response.json(), state);
    return probabilities ? json({ probabilities }) : error("invalid_upstream_response", 502);
  } catch { return error("invalid_upstream_response", 502); }
}

/// GLiDE's repeated-question check for one worker state. Provider errors,
/// including backpressure and its Retry-After, pass through without retries.
async function afkQuestionGlideVerdict(state: unknown, classifyGlide: GlideRequest): Promise<Response> {
  const response = await classifyGlide(state, afkQuestionGlideQuestions);
  if (!response.ok) return response;
  try {
    const probabilities = afkQuestionGlideProbabilities(await response.json());
    return probabilities ? json({ probabilities }) : error("invalid_upstream_response", 502);
  } catch { return error("invalid_upstream_response", 502); }
}

// Evidence projection adds only worker-observed facts and recent message text.
function eotEvidence(value: unknown): boolean {
  if (!object(value)) return false;
  const { latest_user_message, current_assistant_replies, runtime_observations, ...base } = value;
  return glideEvidence(base) && base.phase === "replied"
    && typeof latest_user_message === "string"
    && Array.isArray(current_assistant_replies) && current_assistant_replies.every(v => typeof v === "string")
    && Array.isArray(runtime_observations) && runtime_observations.every(v => typeof v === "string");
}

interface MessageEvidence {
  latest_user_message: string;
  previous_replies: string[];
  message: string;
}

function messageEvidence(value: unknown): value is MessageEvidence {
  return object(value) && Object.keys(value).length === 3
    && typeof value.latest_user_message === "string" && typeof value.message === "string"
    && Array.isArray(value.previous_replies) && value.previous_replies.every(v => typeof v === "string");
}

const OMITTED_REPLIES_MARKER = /^\[[1-9]\d* earlier replies omitted\]$/;

function clipMessageReply(text: string): string {
  const chars = Array.from(text);
  if (chars.length <= 900) return text;
  return `${chars.slice(0, 450).join("")} ... ${chars.slice(-420).join("")}`;
}

// Compact previous_replies and place latest_user_message immediately adjacent
// to message, matching the frozen GLiDE v2 evaluation wire shape. Idempotent
// when callers (such as Go workers) already compacted previous_replies.
function compactMessageStateV2(value: MessageEvidence): MessageEvidence {
  const prevs = value.previous_replies;
  const kept = prevs.length > 5 && !(prevs.length === 6 && OMITTED_REPLIES_MARKER.test(prevs[2]))
    ? [...prevs.slice(0, 2), `[${prevs.length - 5} earlier replies omitted]`, ...prevs.slice(-3)]
    : prevs;
  return {
    previous_replies: kept.map(clipMessageReply),
    latest_user_message: value.latest_user_message,
    message: value.message,
  };
}

async function glideVerdict(state: unknown, questions: typeof eotQuestions | typeof messageQuestions | typeof messageQuestionsV2, classifyGlide: GlideRequest): Promise<Response> {
  const response = await classifyGlide(state, questions);
  if (!response.ok) return response;
  try {
    const value = await readBounded(response);
    const answers = object(value) && object(value.answers) ? value.answers : {};
    for (const [axis, question] of Object.entries(questions)) {
      const answer = answers[axis];
      const scores = object(answer) ? answer.probabilities : undefined;
      const allowed = Object.keys(question.criteria);
      if (!object(scores) || Object.keys(scores).length !== allowed.length
        || !allowed.every(k => probability(scores[k]))
        || Math.abs((Object.values(scores) as number[]).reduce((a, b) => a + b, 0) - 1) > 0.03)
        return error("invalid_upstream_response", 502);
    }
    return json({ answers });
  } catch { return error("invalid_upstream_response", 502); }
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    const message = url.pathname === "/v1/message-relevance";
    const messageV2 = url.pathname === "/v2/message-relevance";
    const eot = url.pathname === "/v1/glide-turn-verdict";
    const handback = url.pathname === "/v1/handback-verdict";
    const questionLocator = url.pathname === "/v1/question-locator";
    const questionLocatorGlide = url.pathname === "/v1/question-locator-glide";
    const afkQuestionGlide = url.pathname === "/v1/afk-question-glide";
    const afkQuestion = url.pathname === "/v1/afk-question-verdict";
    const continuationV2 = url.pathname === "/v2/continuation-verdict";
    const continuation = continuationV2 || url.pathname === "/v1/continuation-verdict";
    if ((!message && !messageV2 && !eot && !handback && !afkQuestion && !afkQuestionGlide && !questionLocator && !questionLocatorGlide && !continuation && url.pathname !== "/v1/turn-verdict" && url.pathname !== "/v2/turn-verdict" && url.pathname !== "/v3/turn-verdict" && url.pathname !== "/v4/turn-verdict" && url.pathname !== "/v5/turn-verdict" && url.pathname !== "/v6/turn-verdict" && url.pathname !== "/v7/turn-verdict") || url.search) return error("not_found", 404);
    if (request.method !== "POST") return error("method_not_allowed", 405, { Allow: "POST" });
    if (request.headers.get("Content-Type")?.split(";")[0].trim().toLowerCase() !== "application/json") {
      return error("unsupported_media_type", 415);
    }
    const fastino = message || messageV2 || handback || eot || questionLocatorGlide || afkQuestionGlide;
    const ownKey = fastino ? request.headers.get("X-Fastino-Key") : null;
    const key = ownKey ?? (fastino ? env.FASTINO_API_KEY : env.TYPESAFE_API_KEY)?.trim();
    if (!key) return error(ownKey === null ? "service_unavailable" : "invalid_fastino_key", ownKey === null ? 503 : 400);
    if (ownKey === null) {
      const ip = request.headers.get("CF-Connecting-IP");
      const limiter = continuation ? env.CONTINUATION_RATE_LIMITER : env.TURN_RATE_LIMITER;
      if (!ip || !limiter) return error("service_unavailable", 503);
      try {
        const { success } = await limiter.limit({ key: ip });
        if (!success) return error("rate_limited", 429, { "Retry-After": "60" });
      } catch {
        return error("service_unavailable", 503);
      }
    }
    const classifyGlide: GlideRequest = async (state, questions) => {
      const response = await glide(state, questions, key);
      if (ownKey === null || response.ok) return response;
      // Return only known-safe fields from errors on a request using a private key.
      // Keep the upstream token-limit signal that triggers the worker's size retry.
      if (response.status === 400) {
        try {
          const body = await readBounded(response);
          if (object(body) && object(body.error) && body.error.code === "input_too_long") {
            return json({ error: { code: "input_too_long" } }, 400);
          }
        } catch { /* Use the status if the provider sent no usable details. */ }
      } else {
        await response.body?.cancel();
      }
      const retryAfter = response.headers.get("Retry-After");
      const headers: Record<string, string> = {};
      if (retryAfter && !retryAfter.includes(key)
        && (/^\d+$/.test(retryAfter) || Number.isFinite(Date.parse(retryAfter)))) {
        headers["Retry-After"] = retryAfter;
      }
      return error("fastino_request_failed", response.status >= 400 ? response.status : 502, headers);
    };
    let state: unknown;
    try {
      state = await readBounded(request, fastino ? GLIDE_BODY_BYTES : MAX_BODY_BYTES);
    } catch (cause) {
      return cause instanceof BodyTooLarge ? error("body_too_large", 413) : error("invalid_json", 400);
    }
    if (message) return messageEvidence(state) ? glideVerdict(state, messageQuestions, classifyGlide) : error("invalid_evidence", 400);
    if (messageV2) return messageEvidence(state) ? glideVerdict(compactMessageStateV2(state), messageQuestionsV2, classifyGlide) : error("invalid_evidence", 400);
    if (eot) return eotEvidence(state) ? glideVerdict(state, eotQuestions, classifyGlide) : error("invalid_evidence", 400);
    if (handback) return glideEvidence(state) ? handbackVerdict(state, classifyGlide) : error("invalid_evidence", 400);
    if (questionLocatorGlide) return questionLocatorRequest(state) ? questionLocatorGlideVerdict(state, classifyGlide) : error("invalid_evidence", 400);
    if (afkQuestionGlide) return afkQuestionRequest(state) ? afkQuestionGlideVerdict(state, classifyGlide) : error("invalid_evidence", 400);
    if (questionLocator) return questionLocatorRequest(state) ? classify(state, key) : error("invalid_evidence", 400);
    if (afkQuestion) return afkQuestionRequest(state) ? classify(state, key) : error("invalid_evidence", 400);
    if (continuationV2) return continuationRequestV2(state) ? classify(state, key, 1, true) : error("invalid_continuation_request", 400);
    if (continuation) return continuationRequest(state) ? classify(state, key) : error("invalid_continuation_request", 400);
    if (url.pathname === "/v7/turn-verdict") {
      return evidenceV6(state) ? classify(state, key, 7) : error("invalid_evidence", 400);
    }
    if (url.pathname === "/v6/turn-verdict") {
      return evidenceV6(state) ? classify(state, key, 6) : error("invalid_evidence", 400);
    }
    if (url.pathname === "/v5/turn-verdict") {
      return evidenceV5(state) ? classify(state, key, 5) : error("invalid_evidence", 400);
    }
    if (url.pathname === "/v4/turn-verdict") {
      return evidenceV4(state) ? classify(state, key, 4) : error("invalid_evidence", 400);
    }
    if (url.pathname === "/v2/turn-verdict" || url.pathname === "/v3/turn-verdict") {
      return evidenceV2(state) ? classify(state, key, url.pathname === "/v3/turn-verdict" ? 3 : 2) : error("invalid_evidence", 400);
    }
    return evidence(state) ? classify(state, key) : error("invalid_evidence", 400);
  },
} satisfies ExportedHandler<Env>;
