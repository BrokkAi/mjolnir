import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import proxy from "../src/index.ts";
import questions from "../../../go/internal/core/data/activity/eot_glide_questions.json" with { type: "json" };
// Captured by relay::verdict::tests::glide_worker_projection_capture_and_large_history_bound.
import state from "./fixtures/eot-glide-worker.json" with { type: "json" };

const env = { TYPESAFE_API_KEY: "", FASTINO_API_KEY: "test-key",
  TURN_RATE_LIMITER: { async limit() { return { success: true }; } } };
const answers = Object.fromEntries(Object.entries(questions).map(([axis, question]) =>
  [axis, { probabilities: Object.fromEntries(Object.keys(question.criteria).map((key, i) => [key, i === 0 ? 1 : 0])) }]));
function request(body: unknown = state) {
  return new Request("https://proxy.example/v1/glide-turn-verdict", { method: "POST",
    headers: { "Content-Type": "application/json", "CF-Connecting-IP": "192.0.2.7" }, body: JSON.stringify(body) });
}
test("EOT GLiDE sends bundled frozen questions and validates complete distributions", async t => {
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url, "https://api.fastino.ai/v1/systemone");
    assert.equal(new Headers(options?.headers).get("X-API-Key"), env.FASTINO_API_KEY);
    assert.deepEqual(JSON.parse(options!.body as string), { model: "fastino/GLiDE", state, questions, store: false });
    return Response.json({ answers });
  });
  const response = await proxy.fetch(request(), env);
  assert.equal(response.status, 200);
  assert.deepEqual(await response.json(), { answers });
});
test("EOT rejects incomplete provider distributions", async t => {
  const { attention, ...legacy } = answers;
  assert.ok(attention);
  t.mock.method(globalThis, "fetch", async () => Response.json({ answers: legacy }));
  assert.equal((await proxy.fetch(request(), env)).status, 502);
});
test("EOT provider backpressure preserves status and Retry-After", async t => {
  const mock = t.mock.method(globalThis, "fetch", async () => new Response("busy", { status: 429, headers: { "Retry-After": "17" } }));
  const response = await proxy.fetch(request(), env);
  assert.equal(response.status, 429);
  assert.equal(response.headers.get("Retry-After"), "17");
  assert.equal(await response.text(), "busy");
  assert.equal(mock.mock.callCount(), 1);
});
test("Fastino BYOK bypasses the proxy limit and contains its credential", async t => {
  const key = "personal-fastino-key";
  let admit = 0;
  const denied = { ...env, TURN_RATE_LIMITER: { async limit() { admit++; return { success: false }; } } };
  const outbound = t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url, "https://api.fastino.ai/v1/systemone");
    assert.equal(options?.redirect, "manual");
    assert.equal(new Headers(options?.headers).get("X-API-Key"), key);
    return new Response(key, { status: 429, headers: { "Retry-After": "17", "X-Fastino-Key": key } });
  });
  const withoutKey = await proxy.fetch(request(), denied);
  assert.equal(withoutKey.status, 429);
  assert.deepEqual(await withoutKey.json(), { error: "rate_limited" });
  const ownRequest = request();
  ownRequest.headers.set("X-Fastino-Key", key);
  const withKey = await proxy.fetch(ownRequest, denied);
  assert.equal(withKey.status, 429);
  assert.equal(withKey.headers.get("Retry-After"), "17");
  assert.equal(withKey.headers.get("X-Fastino-Key"), null);
  assert.deepEqual(await withKey.json(), { error: "fastino_request_failed" });
  assert.equal(admit, 1);
  assert.equal(outbound.mock.callCount(), 1);
});
test("EOT applies admission and the GLiDE-derived body bound before provider work", async t => {
  const mock = t.mock.method(globalThis, "fetch", async () => Response.json({ answers }));
  assert.equal((await proxy.fetch(request(), { ...env, TURN_RATE_LIMITER: { async limit() { return { success: false }; } } })).status, 429);
  assert.equal((await proxy.fetch(request({ ...state, latest_user_message: "x".repeat(257 * 1024) }), env)).status, 413);
  assert.equal(mock.mock.callCount(), 0);
  assert.equal((await proxy.fetch(request({ ...state, latest_user_message: "x".repeat(81 * 1024) }), env)).status, 200);
  assert.equal((await proxy.fetch(request({ model: "override", state, questions }), env)).status, 400);
});

// Hard-won: dc4c34617: a client-side byte cap made long turns permanently unclassifiable
test("GLiDE forwards a 200 KiB authorization reply without legacy field caps", async t => {
  const large = { ...state, harness: "a".repeat(100), user_prompt_tail: "x".repeat(2048),
    assistant_text_tail: "x".repeat(4096), authorization: { ...state.authorization,
    messages: [{ id: "u", role: "user", text: "Complete task" },
      { id: "a".repeat(512), role: "assistant", text: "synthetic reply ".repeat(14000) }] } };
  const mock = t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(url, "https://api.fastino.ai/v1/systemone");
    assert.deepEqual(JSON.parse(options!.body as string).state, large);
    return Response.json({ answers });
  });
  assert.equal((await proxy.fetch(request(large), env)).status, 200);
  assert.equal(mock.mock.callCount(), 1);
  assert.equal((await proxy.fetch(request({ ...large, authorization: {
    ...large.authorization, messages: [{ id: "bad", role: "assistant", text: 123 }]
  } }), env)).status, 400);
  assert.equal(mock.mock.callCount(), 1);
});

// Hard-won: 11eb448d5: Cloudflare Workers rejects fetch redirect: "error" with TypeError on every GLiDE call
test("GLiDE uses manual redirects and turns 3xx responses into 502 without leaking headers or body", async t => {
  const key = "personal-fastino-key";
  for (const status of [301, 302, 307, 308]) {
    const outbound = t.mock.method(globalThis, "fetch", async (_url, options) => {
      assert.equal(options?.redirect, "manual");
      return new Response(key, { status, headers: { Location: "https://elsewhere.example/steal" } });
    });
    const shared = await proxy.fetch(request(), env);
    assert.equal(shared.status, 502);
    assert.equal(shared.headers.get("Location"), null);
    assert.deepEqual(await shared.json(), { error: "upstream_failure" });

    const own = request();
    own.headers.set("X-Fastino-Key", key);
    const byok = await proxy.fetch(own, env);
    assert.equal(byok.status, 502);
    assert.equal(byok.headers.get("Location"), null);
    assert.deepEqual(await byok.json(), { error: "fastino_request_failed" });
    assert.equal(outbound.mock.callCount(), 2);
    outbound.mock.restore();
  }
});

test("a message has its own questions and requires no completed turn", async t => {
  const input = { latest_user_message: "Why did it fail?", previous_replies: ["Checking."], message: "A stale lock." };
  const result = { answers: {
    answer: { probabilities: { yes: 1, no: 0 } },
    importance: { probabilities: { zero: 0, one: 0, two: 0, three: 1, four: 0, five: 0 } },
  } };
  const mock = t.mock.method(globalThis, "fetch", async (_url, options) => {
    const { state: sent, questions: q } = JSON.parse(options!.body as string);
    assert.deepEqual(sent, input);
    assert.deepEqual(Object.keys(q), ["answer", "importance"]);
    return Response.json(result);
  });
  const ask = (body: unknown) => proxy.fetch(new Request("https://proxy.example/v1/message-relevance", request(body)), env);
  assert.equal((await ask(state)).status, 400);
  assert.equal(mock.mock.callCount(), 0);
  assert.deepEqual(await (await ask(input)).json(), result);
  result.answers.answer.probabilities.yes = 0;
  assert.equal((await ask(input)).status, 502);
});

test("v2 message relevance pins frozen questions, compacts previous_replies idempotently, and validates all five axes", async t => {
  const bytes = readFileSync(new URL("../../../go/internal/core/data/activity/message_relevance_v2.json", import.meta.url));
  assert.equal(
    createHash("sha256").update(bytes).digest("hex"),
    "e89edc5c2196ac08587ecee8e11b373999c70946ceafb54d119e9bd38153d43a",
  );
  const longReply = "🚀".repeat(450) + "middle".repeat(40) + "锁".repeat(420);
  const input = {
    latest_user_message: "Why did it fail?",
    previous_replies: [longReply, "r1", "r2", "r3", "r4", "r5", "r6", "r7", "r8", "r9"],
    message: "A stale lock.",
  };
  const expectedState = {
    previous_replies: ["🚀".repeat(450) + " ... " + "锁".repeat(420), "r1", "[5 earlier replies omitted]", "r7", "r8", "r9"],
    latest_user_message: "Why did it fail?",
    message: "A stale lock.",
  };
  const result = { answers: {
    answer: { probabilities: { yes: 1, no: 0 } },
    answer_operator_view: { probabilities: { pin_as_answer: 1, skip_not_answer: 0 } },
    answer_role: { probabilities: {
      direct_answer: 1, implicit_review_or_check_result: 0, partial_finding_or_correction: 0,
      unsolicited_info_on_work_order: 0, already_answered_recap_or_followup: 0,
      plan_promise_or_unconfirmed_guess: 0, sidestep_or_question_back_only: 0, routine_action_or_progress: 0,
    } },
    user_intent_in_context: { probabilities: {
      explicit_question: 1, implicit_info_review_or_check: 0, task_plus_info_or_audit: 0, pure_work_or_approval: 0,
    } },
    importance: { probabilities: { zero: 0, one: 0, two: 0, three: 1, four: 0, five: 0 } },
  } };
  const mock = t.mock.method(globalThis, "fetch", async (_url, options) => {
    const { state: sent, questions: q } = JSON.parse(options!.body as string);
    assert.deepEqual(sent, expectedState);
    assert.deepEqual(Object.keys(sent), ["previous_replies", "latest_user_message", "message"]);
    assert.deepEqual(Object.keys(q), ["answer", "answer_operator_view", "answer_role", "user_intent_in_context", "importance"]);
    return Response.json(result);
  });
  const ask = (body: unknown) => proxy.fetch(new Request("https://proxy.example/v2/message-relevance", request(body)), env);
  assert.equal((await ask(state)).status, 400);
  assert.equal(mock.mock.callCount(), 0);
  // Raw uncompacted input is compacted on the wire.
  assert.deepEqual(await (await ask(input)).json(), result);
  // Already-compacted worker input passes through idempotently without losing the omitted count.
  assert.deepEqual(await (await ask(expectedState)).json(), result);
  // Missing one of the five axes returns 502.
  const incomplete = { answers: { answer: result.answers.answer, importance: result.answers.importance } };
  t.mock.method(globalThis, "fetch", async () => Response.json(incomplete));
  assert.equal((await ask(input)).status, 502);
});
