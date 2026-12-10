// Dictation: record from the microphone, and have the daemon transcribe it.
//
// The daemon transcribes with the first of three things it has: a Codex
// profile's ChatGPT login, a Codex profile's OpenAI API key, or a speech
// engine it downloads once and runs on its own machine.
//
// The browser records with MediaRecorder in whatever container it prefers
// (WebM in Chromium, MP4 in Safari). The daemon's transcription takes the
// format the terminal's recorder writes, 16 kHz mono 16-bit PCM in a WAV file,
// so a finished recording is decoded, resampled and re-encoded here before it
// is sent. Nothing is uploaded while recording, and a discarded recording
// never leaves the page.

import { useCallback, useEffect, useRef, useState } from 'react';
import { ApiError, getTranscriptionStatus, transcribeAudio } from '../../api/client';
import type { TranscriptionStatus } from '../../api/types';
import { describeError } from './format';
import { t, tf } from '../../l10n';

const SAMPLE_RATE = 16_000;
const WAV_HEADER_BYTES = 44;
/**
 * The daemon refuses a transcription upload over 25 MB, the limit OpenAI
 * documents for it. At 16 kHz mono 16-bit that is about 13 minutes 39
 * seconds; recording stops there and what was said is transcribed.
 */
export const MAX_DICTATION_SECONDS = Math.floor((25 * 1024 * 1024 - WAV_HEADER_BYTES) / (SAMPLE_RATE * 2));

/** The page can record: a secure context with a microphone API and an audio decoder. */
export function dictationSupported(): boolean {
  return (
    typeof navigator !== 'undefined' &&
    typeof navigator.mediaDevices?.getUserMedia === 'function' &&
    typeof MediaRecorder !== 'undefined' &&
    typeof OfflineAudioContext !== 'undefined'
  );
}

/** Mono samples in [-1, 1] as a 16-bit PCM WAV file. */
export function encodeWav(samples: Float32Array, sampleRate: number): Blob {
  const data = new DataView(new ArrayBuffer(WAV_HEADER_BYTES + samples.length * 2));
  const ascii = (offset: number, text: string) => {
    for (let index = 0; index < text.length; index += 1) data.setUint8(offset + index, text.charCodeAt(index));
  };
  ascii(0, 'RIFF');
  data.setUint32(4, 36 + samples.length * 2, true);
  ascii(8, 'WAVE');
  ascii(12, 'fmt ');
  data.setUint32(16, 16, true); // size of the format chunk
  data.setUint16(20, 1, true); // PCM
  data.setUint16(22, 1, true); // one channel
  data.setUint32(24, sampleRate, true);
  data.setUint32(28, sampleRate * 2, true); // bytes per second
  data.setUint16(32, 2, true); // bytes per frame
  data.setUint16(34, 16, true); // bits per sample
  ascii(36, 'data');
  data.setUint32(40, samples.length * 2, true);
  for (let index = 0; index < samples.length; index += 1) {
    const sample = Math.max(-1, Math.min(1, samples[index] ?? 0));
    data.setInt16(WAV_HEADER_BYTES + index * 2, sample < 0 ? sample * 0x8000 : sample * 0x7fff, true);
  }
  return new Blob([data], { type: 'audio/wav' });
}

/** A browser recording as the WAV file the daemon transcribes. */
async function toSpeechWav(recording: Blob): Promise<Blob> {
  // Decoding in a context that runs at the target rate resamples to it.
  const context = new OfflineAudioContext(1, 1, SAMPLE_RATE);
  const audio = await context.decodeAudioData(await recording.arrayBuffer());
  const mono = new Float32Array(audio.length);
  for (let channel = 0; channel < audio.numberOfChannels; channel += 1) {
    const samples = audio.getChannelData(channel);
    for (let index = 0; index < samples.length; index += 1) mono[index] = (mono[index] ?? 0) + (samples[index] ?? 0) / audio.numberOfChannels;
  }
  return encodeWav(mono, SAMPLE_RATE);
}

interface Recording {
  /** Stop and resolve with everything recorded. */
  finish(): Promise<Blob>;
  /** Stop and drop what was recorded. */
  discard(): void;
}

async function startRecording(): Promise<Recording> {
  const stream = await navigator.mediaDevices.getUserMedia({ audio: true });
  const release = () => {
    for (const track of stream.getTracks()) track.stop();
  };
  let recorder: MediaRecorder;
  try {
    recorder = new MediaRecorder(stream);
  } catch (error) {
    release();
    throw error;
  }
  const chunks: Blob[] = [];
  recorder.addEventListener('dataavailable', event => {
    if (event.data.size > 0) chunks.push(event.data);
  });
  recorder.start();
  return {
    finish: () =>
      new Promise<Blob>((resolve, reject) => {
        // A recorder whose microphone went away has already stopped, and
        // stopping it again raises no event to wait for.
        if (recorder.state === 'inactive') {
          release();
          resolve(new Blob(chunks, { type: recorder.mimeType }));
          return;
        }
        recorder.addEventListener('stop', () => {
          release();
          resolve(new Blob(chunks, { type: recorder.mimeType }));
        });
        recorder.addEventListener('error', () => {
          release();
          reject(new Error(t('The recording failed.')));
        });
        recorder.stop();
      }),
    discard: () => {
      if (recorder.state !== 'inactive') recorder.stop();
      release();
    },
  };
}

function microphoneFailure(error: unknown): string {
  const name = error instanceof DOMException ? error.name : '';
  if (name === 'NotAllowedError' || name === 'SecurityError') {
    return t('Microphone access was refused. Allow it for this app in your system or browser settings, then try again.');
  }
  if (name === 'NotFoundError' || name === 'OverconstrainedError') return t('No microphone was found.');
  return tf('Could not start recording: %s', describeError(error));
}

function transcriptionFailure(error: unknown): string {
  if (error instanceof ApiError && error.status === 404) return t('This daemon is too old for dictation. Update Mjolnir on its machine.');
  return tf('Could not transcribe the recording: %s', describeError(error));
}

/**
 * What to tell the person while the daemon's local speech engine is not
 * installed yet: their first dictation waits for its download.
 */
function firstUseNotice(status: TranscriptionStatus): string | null {
  if (status.backend !== 'local' || status.local_engine === 'installed') return null;
  const megabytes = Math.round(status.download_bytes / 1_000_000);
  return status.local_engine === 'installing'
    ? tf('The daemon is downloading its speech model (about %d MB). This dictation is transcribed when that finishes.', megabytes)
    : tf("The first dictation downloads a speech model to the daemon's machine (about %d MB, once). This one is transcribed when that finishes.", megabytes);
}

export type DictationPhase = 'idle' | 'starting' | 'recording' | 'transcribing';

export interface Dictation {
  phase: DictationPhase;
  /** Whole seconds recorded so far. */
  seconds: number;
  /** Something the person should know while this dictation runs, which is not a failure. */
  notice: string | null;
  /** Start recording, or stop and transcribe what was recorded. */
  toggle: () => void;
  /** Stop recording and drop it. */
  discard: () => void;
}

/** The event a shell (the desktop menu) sends to start or stop dictation in one session's composer. */
export const DICTATE_EVENT = 'mj-dictate';

/**
 * One composer's dictation. `profileId` is the session's own profile, which
 * the daemon tries first when it looks for a login to transcribe with.
 */
export function useDictation(sessionId: string, profileId: string, onText: (text: string) => void, onError: (message: string) => void): Dictation {
  const [phase, setPhase] = useState<DictationPhase>('idle');
  const [seconds, setSeconds] = useState(0);
  const [notice, setNotice] = useState<string | null>(null);
  // The phase as the callbacks below see it: two clicks in one frame must not
  // both start a recording.
  const current = useRef<DictationPhase>('idle');
  const recording = useRef<Recording | null>(null);
  const request = useRef<AbortController | null>(null);
  const move = useCallback((next: DictationPhase) => {
    current.current = next;
    setPhase(next);
    // A notice describes the dictation in progress and ends with it.
    if (next === 'idle') setNotice(null);
  }, []);

  const finish = useCallback(async () => {
    const active = recording.current;
    if (current.current !== 'recording' || !active) return;
    recording.current = null;
    move('transcribing');
    const controller = new AbortController();
    request.current = controller;
    try {
      const wav = await toSpeechWav(await active.finish());
      const { text } = await transcribeAudio(profileId, wav, controller.signal);
      if (!controller.signal.aborted && text.trim()) onText(text.trim());
    } catch (error) {
      if (!controller.signal.aborted) onError(transcriptionFailure(error));
    } finally {
      if (request.current === controller) {
        request.current = null;
        move('idle');
      }
    }
  }, [move, onError, onText, profileId]);

  const begin = useCallback(async () => {
    if (current.current !== 'idle') return;
    move('starting');
    const controller = new AbortController();
    request.current = controller;
    try {
      // Asked before the microphone is opened, so a daemon that cannot
      // transcribe says so before anything is recorded.
      let status: TranscriptionStatus;
      try {
        status = await getTranscriptionStatus(profileId, controller.signal);
      } catch (error) {
        if (!controller.signal.aborted) onError(transcriptionFailure(error));
        return;
      }
      if (controller.signal.aborted) return;
      if (status.backend === 'none') {
        // The daemon's reason names all three things it looked for.
        onError(tf('Dictation is unavailable: %s.', status.reason));
        return;
      }
      setNotice(firstUseNotice(status));
      let started: Recording;
      try {
        started = await startRecording();
      } catch (error) {
        if (!controller.signal.aborted) onError(microphoneFailure(error));
        return;
      }
      if (controller.signal.aborted) {
        started.discard();
        return;
      }
      recording.current = started;
      setSeconds(0);
      move('recording');
    } finally {
      // `discard` already settled the phase when it cancelled this attempt.
      if (request.current === controller) {
        request.current = null;
        // Read again: the awaits above let other callbacks change it.
        if ((current.current as DictationPhase) === 'starting') move('idle');
      }
    }
  }, [move, onError, profileId]);

  const discard = useCallback(() => {
    request.current?.abort();
    request.current = null;
    recording.current?.discard();
    recording.current = null;
    move('idle');
  }, [move]);

  const toggle = useCallback(() => {
    if (current.current === 'idle') void begin();
    else if (current.current === 'recording') void finish();
  }, [begin, finish]);

  useEffect(() => {
    if (phase !== 'recording') return;
    const startedAt = Date.now();
    const timer = window.setInterval(() => {
      const elapsed = Math.floor((Date.now() - startedAt) / 1000);
      setSeconds(elapsed);
      if (elapsed >= MAX_DICTATION_SECONDS) void finish();
    }, 250);
    return () => window.clearInterval(timer);
  }, [phase, finish]);

  useEffect(() => {
    const onDictate = (event: Event) => {
      if ((event as CustomEvent<string>).detail === sessionId) toggle();
    };
    window.addEventListener(DICTATE_EVENT, onDictate);
    return () => window.removeEventListener(DICTATE_EVENT, onDictate);
  }, [sessionId, toggle]);

  // Leaving the conversation ends the recording: nothing keeps a microphone
  // open for a composer that is gone.
  useEffect(() => discard, [discard, sessionId]);

  return { phase, seconds, notice, toggle, discard };
}
