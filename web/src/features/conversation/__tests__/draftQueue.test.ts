import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { putDraft } from "../../../api/client";
import { useSessionStore } from "../../../stores/useSessionStore";
import {
  DRAFT_SAVE_DELAY_MS,
  beginDraftRead,
  clearSentDraft,
  clearAllDraftState,
  draftRevision,
  editDraft,
  finishDraftRead,
  flushDraftSave,
  getDraftSaveError,
  getPendingDraft,
  scheduleDraftSave,
  writeDraftNow,
} from "../draftQueue";

vi.mock("../../../api/client", () => ({
  putDraft: vi.fn(),
  configureApi: vi.fn(),
}));

const flushMicrotasks = () => Promise.resolve().then(() => Promise.resolve());

describe("draft state across sign-out", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.mocked(putDraft).mockReset();
    clearAllDraftState();
  });
  afterEach(() => {
    clearAllDraftState();
    vi.useRealTimers();
  });

  it("cancels a pending save timer so the next viewer sees no leaked text", () => {
    vi.mocked(putDraft).mockResolvedValue(undefined);
    scheduleDraftSave("s1", "private words");
    expect(getPendingDraft("s1")).toBe("private words");

    useSessionStore.getState().handleSignedOut();
    vi.advanceTimersByTime(DRAFT_SAVE_DELAY_MS * 2);

    expect(putDraft).not.toHaveBeenCalled();
    expect(getPendingDraft("s1")).toBeNull();
  });

  it("drops the completion of a write in flight: no follow-up write and no recorded save", async () => {
    let finish: () => void = () => {};
    vi.mocked(putDraft).mockImplementation(
      () => new Promise<void>((resolve) => (finish = resolve)),
    );
    writeDraftNow("s1", "one");
    expect(putDraft).toHaveBeenCalledTimes(1);
    scheduleDraftSave("s1", "two"); // newer text waiting behind the write in flight

    useSessionStore.getState().handleSignedOut();
    finish();
    await flushMicrotasks();
    vi.advanceTimersByTime(DRAFT_SAVE_DELAY_MS * 2);
    await flushMicrotasks();

    expect(putDraft).toHaveBeenCalledTimes(1); // "two" never goes out
    expect(getPendingDraft("s1")).toBeNull();
    // The old write was not recorded as saved for the next viewer: "one" still needs a write.
    vi.mocked(putDraft).mockResolvedValue(undefined);
    scheduleDraftSave("s1", "one");
    expect(getPendingDraft("s1")).toBe("one");
  });

  it("does not clear a later sign-in's draft using an earlier send identity", () => {
    vi.mocked(putDraft).mockResolvedValue(undefined);
    editDraft('s1', 'old');
    const sent = draftRevision('s1');
    clearAllDraftState();
    editDraft('s1', 'new');
    clearSentDraft('s1', sent, sent.text);
    expect(getPendingDraft('s1')).toBe('new');
    expect(putDraft).not.toHaveBeenCalled();
  });

  it('does not clear a draft for an empty or mismatched submitted value', () => {
    editDraft('s1', 'saved draft');
    const revision = draftRevision('s1');
    clearSentDraft('s1', revision, '');
    clearSentDraft('s1', revision, 'different');
    expect(getPendingDraft('s1')).toBe('saved draft');
    expect(putDraft).not.toHaveBeenCalled();
  });

  it("invalidates an old saved value during a fresh read, including same-text edits", async () => {
    vi.mocked(putDraft).mockResolvedValue(undefined);
    writeDraftNow('s1', 'old');
    await flushMicrotasks();
    const read = beginDraftRead('s1');
    expect(read).not.toBeNull();
    editDraft('s1', 'old');
    expect(finishDraftRead('s1', read!, 'remote')).toBe(false);
    vi.advanceTimersByTime(DRAFT_SAVE_DELAY_MS);
    await flushMicrotasks();
    expect(vi.mocked(putDraft).mock.calls.map(call => call[1])).toEqual(['old', 'old']);
  });

  it("does not start a server read over a pending local draft", () => {
    editDraft('s1', 'waiting');
    expect(beginDraftRead('s1')).toBeNull();
  });

  it("invalidates an old send after repeated clean reads reveal a different server draft", async () => {
    vi.mocked(putDraft).mockResolvedValue(undefined);
    editDraft('s1', 'sent');
    const sent = draftRevision('s1');
    flushDraftSave('s1');
    await flushMicrotasks();
    expect(beginDraftRead('s1')).not.toBeNull();
    const replay = beginDraftRead('s1');
    expect(replay).not.toBeNull();
    expect(finishDraftRead('s1', replay!, 'remote')).toBe(true);
    clearSentDraft('s1', sent, sent.text);
    expect(vi.mocked(putDraft).mock.calls.map(call => call[1])).toEqual(['sent']);
    expect(getPendingDraft('s1')).toBeNull();
  });
});

describe("failed draft writes", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.mocked(putDraft).mockReset();
    clearAllDraftState();
  });
  afterEach(() => {
    clearAllDraftState();
    vi.useRealTimers();
  });

  it("still writes a newer edit made while a failing write was in flight", async () => {
    let fail: (error: Error) => void = () => {};
    vi.mocked(putDraft).mockImplementationOnce(
      () => new Promise<void>((_resolve, reject) => (fail = reject)),
    );
    vi.mocked(putDraft).mockResolvedValue(undefined);
    writeDraftNow("s1", "one");
    scheduleDraftSave("s1", "two"); // typed while "one" is in flight
    fail(new Error("offline"));
    await flushMicrotasks();
    vi.advanceTimersByTime(DRAFT_SAVE_DELAY_MS * 2);
    await flushMicrotasks();

    expect(vi.mocked(putDraft).mock.calls.map((call) => call[1])).toEqual(["one", "two"]);
    expect(getPendingDraft("s1")).toBeNull();
    expect(getDraftSaveError("s1")).toBeNull();
  });

  it("keeps the unsaved draft, reports the failure, retries when online, and clears with sign-out state", async () => {
    vi.mocked(putDraft).mockRejectedValueOnce(new Error("offline"));
    vi.mocked(putDraft).mockResolvedValue(undefined);
    writeDraftNow("s1", "kept");
    await flushMicrotasks();

    expect(getPendingDraft("s1")).toBe("kept");
    expect(getDraftSaveError("s1")).toBe("offline");
    expect(putDraft).toHaveBeenCalledTimes(1); // no retry loop

    window.dispatchEvent(new Event("online"));
    await flushMicrotasks();
    expect(putDraft).toHaveBeenCalledTimes(2);
    expect(getPendingDraft("s1")).toBeNull();
    expect(getDraftSaveError("s1")).toBeNull();

    vi.mocked(putDraft).mockRejectedValue(new Error("offline"));
    writeDraftNow("s1", "private");
    await flushMicrotasks();
    expect(getDraftSaveError("s1")).toBe("offline");
    clearAllDraftState();
    window.dispatchEvent(new Event("online"));
    await flushMicrotasks();
    expect(putDraft).toHaveBeenCalledTimes(3); // a signed-out viewer's text is not retried
    expect(getDraftSaveError("s1")).toBeNull();
  });
});
