// SPDX-License-Identifier: GPL-3.0-or-later
use serde_json::{Value, json};
use std::{
    fs::File,
    io::{self, BufRead, Read, Write},
    path::PathBuf,
    sync::{
        Arc,
        mpsc::{self, Receiver, Sender, SyncSender},
    },
    time::{Duration, Instant},
};
use tinyasr::{Models, SAMPLE_RATE, Transcription, VadState};

const BLOCK: usize = 512;
const RATE: usize = SAMPLE_RATE as usize;
const PAUSE: usize = RATE * 700 / 1000;
const PRE_ROLL: usize = RATE / 4;
const SHORT_LEAD: usize = RATE / 2;
const SHORT_TAIL: usize = RATE * 80 / 1000;
const LONG_TAIL: usize = RATE * 160 / 1000;

const PREVIEW_PAUSE: usize = RATE * 320 / 1000;
type Transcript = Result<String, String>;

struct Job {
    audio: Vec<f32>,
    language: String,
    short: bool,
    reply: Sender<Transcript>,
}

struct Engine {
    models: Arc<Models>,
    jobs: SyncSender<Job>,
}

impl Engine {
    fn new(models: Models) -> io::Result<Self> {
        let models = Arc::new(models);
        let decoder = Arc::clone(&models);
        // One worker, no backlog of speculative work when a speaker resumes.
        let (jobs, rx) = mpsc::sync_channel::<Job>(0);
        std::thread::Builder::new().spawn(move || {
            while let Ok(job) = rx.recv() {
                let text = decoder.decode_command(job.audio, &job.language, job.short);
                let _ = job.reply.send(text);
            }
        })?;
        Ok(Self { models, jobs })
    }
}

struct Utterance {
    id: String,
    language: String,
    samples: Vec<f32>,
    state: VadState,
    checked: usize,
    last_voice: Option<Instant>,
    pending: Option<Receiver<Transcript>>,
    voiced: Vec<usize>, // sample offsets of speech blocks
}
impl Utterance {
    fn push(&mut self, engine: &Engine, data: &[u8]) -> bool {
        self.samples.extend(
            data.chunks_exact(2)
                .map(|s| i16::from_le_bytes([s[0], s[1]]) as f32 / 32768.0),
        );
        while self.checked + BLOCK <= self.samples.len() {
            let pos = self.checked;
            self.checked += BLOCK;
            let speech = engine
                .models
                .detector()
                .chunk(&mut self.state, &self.samples[pos..self.checked])
                > 0.45;
            if self.observe(speech) {
                return true;
            }
        }
        self.preview(&engine.jobs);
        false
    }

    fn observe(&mut self, speech: bool) -> bool {
        if speech {
            self.pending = None;
            self.last_voice = Some(Instant::now());
            self.voiced.push(self.checked - BLOCK);
        }
        if let Some(&last) = self.voiced.last()
            && self.checked - (last + BLOCK) >= PAUSE
        {
            if self.voiced.len() >= 4 {
                return true;
            }
            self.voiced.clear();
        }
        false
    }

    fn preview(&mut self, jobs: &SyncSender<Job>) {
        // Never stall incoming PCM. For uploads and buffered audio wait for
        // real silence too, so a burst of frames doesn't start wasted work.
        if self.pending.is_some()
            || self.voiced.len() < 4
            || self.checked - (self.voiced.last().unwrap() + BLOCK) < PREVIEW_PAUSE
            || !self
                .last_voice
                .is_some_and(|t| t.elapsed() >= Duration::from_millis(200))
        {
            return;
        }
        let (start, end, short) = self.segment().unwrap();
        if end - start <= Models::INTERACTIVE_LIMIT {
            let (job, rx) = self.job(start, end, short);
            if jobs.try_send(job).is_ok() {
                self.pending = Some(rx);
            }
        }
    }

    fn segment(&self) -> Option<(usize, usize, bool)> {
        if self.voiced.len() < 3 {
            return None;
        }
        let first = self.voiced[0];
        let last = self.voiced.last()? + BLOCK;
        let short = last - first <= PAUSE;
        let tail = if short { SHORT_TAIL } else { LONG_TAIL };
        Some((
            first.saturating_sub(PRE_ROLL),
            (last + tail).min(self.samples.len()),
            short,
        ))
    }

    fn job(&self, start: usize, end: usize, short: bool) -> (Job, Receiver<Transcript>) {
        let mut audio = vec![0.0; if short { SHORT_LEAD } else { 0 }];
        audio.extend_from_slice(&self.samples[start..end]);
        let (reply, rx) = mpsc::channel();
        (
            Job {
                audio,
                language: self.language.clone(),
                short,
                reply,
            },
            rx,
        )
    }

    fn finish(self, engine: &Engine) -> Transcript {
        let Some((start, end, short)) = self.segment() else {
            return Ok(String::new());
        };
        if end - start <= Models::COMMAND_LIMIT {
            // Both tails fit inside PREVIEW_PAUSE. Until a new speech block
            // invalidates the receiver, the cropped audio is identical.
            let rx = if let Some(rx) = self.pending {
                rx
            } else {
                let (job, rx) = self.job(start, end, short);
                engine.jobs.send(job).map_err(|_| "decoder stopped")?;
                rx
            };
            return rx.recv().map_err(|_| "decoder stopped")?;
        }
        let audio = &self.samples[start..end];
        let models = &engine.models;
        let t = Transcription::from_detected(models, &self.language, audio, start, &self.voiced)?;
        Ok(t.flatten()
            .map(|word| word.text)
            .collect::<Vec<_>>()
            .join(" "))
    }
}

fn main() -> Result<(), Box<dyn std::error::Error>> {
    let root = PathBuf::from(std::env::var("QUASAR_PLUGIN_ROOT")?);
    let mut pipe = std::env::var("QUASAR_PLUGIN_STT_FD")
        .ok()
        .map(|fd| File::open(format!("/proc/self/fd/{fd}")))
        .transpose()?;
    let mut engine = None;
    let mut active: Option<Utterance> = None;
    let mut out = io::stdout().lock();
    for row in io::stdin().lock().lines() {
        let req: Value = serde_json::from_str(&row?)?;
        let mut res = json!({"status":{"state":"running"}});
        let method = req["method"].as_str().ok_or("method")?;
        let mut finish = false;
        match method {
            "start" | "status" => {}
            "stt.start" => {
                let language = req["language"].as_str().ok_or("language")?;
                if active.is_some()
                    || req["format"] != "s16le"
                    || req["sample_rate"] != 16000
                    || req["channels"] != 1
                    || !matches!(language, "ru" | "en" | "uk")
                {
                    return Err("format".into());
                }
                if engine.is_none() {
                    let path = root.join("models/silero_vad.onnx");
                    let mut models = Models::load_file(root.join("models/en-ru-uk.tzf"), path)?;
                    models.set_threads(3);
                    engine = Some(Engine::new(models)?);
                }
                active = Some(Utterance {
                    id: req["session_id"].as_str().ok_or("session")?.to_owned(),
                    language: language.to_owned(),
                    samples: vec![],
                    state: VadState::new(),
                    last_voice: None,
                    pending: None,
                    checked: 0,
                    voiced: Vec::new(),
                });
            }
            "stt.push" | "stt.finish" => {
                let utterance = active.as_mut().ok_or("no session")?;
                if req["session_id"] != utterance.id {
                    return Err("session".into());
                }
                if method == "stt.push" {
                    let n = req["bytes"].as_u64().ok_or("bytes")? as usize;
                    if n == 0 || n > 3200 || n % 2 != 0 || utterance.samples.len() + n / 2 > 480000
                    {
                        return Err("size".into());
                    }
                    let mut buf = [0u8; 3200];
                    pipe.as_mut().ok_or("pipe")?.read_exact(&mut buf[..n])?;
                    finish = utterance.push(engine.as_ref().unwrap(), &buf[..n]);
                } else {
                    finish = true
                }
            }
            "stt.cancel" => active = None,
            "stop" => res = json!({"status":{"state":"stopped"}}),
            _ => res["error"] = json!("unknown method"),
        }
        if finish {
            let text = active.take().unwrap().finish(engine.as_ref().unwrap())?;
            res["recognition"] = json!({"text":text,"final":true});
        }
        writeln!(out, "{res}")?;
        out.flush()?;
        if method == "stop" {
            break;
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;

    fn utterance(blocks: &[usize], length: usize) -> Utterance {
        Utterance {
            id: "test".into(),
            language: "ru".into(),
            samples: vec![0.0; length],
            state: VadState::new(),
            last_voice: None,
            pending: None,
            checked: length,
            voiced: blocks.iter().map(|b| b * BLOCK).collect(),
        }
    }

    #[test]
    fn silence_and_isolated_clicks_have_no_segment() {
        for blocks in [&[][..], &[0], &[0, 1]] {
            assert_eq!(utterance(blocks, RATE).segment(), None);
        }
    }

    #[test]
    fn explicit_finish_clamps_both_edges() {
        let length = 3 * BLOCK + 123;
        assert_eq!(
            utterance(&[0, 1, 2], length).segment(),
            Some((0, length, true))
        );
    }

    #[test]
    fn duration_includes_internal_pauses() {
        let short = utterance(&[10, 20, 30], 2 * RATE);
        assert_eq!(
            short.segment(),
            Some((10 * BLOCK - PRE_ROLL, 31 * BLOCK + SHORT_TAIL, true))
        );
        let long = utterance(&[10, 20, 31], 2 * RATE);
        assert_eq!(
            long.segment(),
            Some((10 * BLOCK - PRE_ROLL, 32 * BLOCK + LONG_TAIL, false))
        );
    }

    #[test]
    fn decoder_keeps_alternatives_for_interactive_phrases() {
        assert_eq!(
            Models::command_beam(true, SHORT_LEAD + PAUSE),
            tinyasr::DEFAULT_BEAM
        );
        assert_eq!(Models::command_beam(false, PAUSE + BLOCK), 8);
        assert_eq!(Models::command_beam(false, 6 * RATE), 8);
        assert_eq!(Models::command_beam(false, 6 * RATE + 1), 1);
    }

    fn paused() -> Utterance {
        let mut u = utterance(&[0, 1, 2, 3], 4 * BLOCK + PREVIEW_PAUSE);
        u.last_voice = Some(Instant::now() - Duration::from_millis(320));
        u
    }

    #[test]
    fn early_decode_waits_for_confirmation_and_reuses_the_same_crop() {
        let (tx, rx) = mpsc::sync_channel(2);
        let mut u = paused();
        u.preview(&tx);
        let job = rx.try_recv().unwrap();
        assert_eq!(job.audio.len(), SHORT_LEAD + 4 * BLOCK + SHORT_TAIL);
        job.reply.send(Ok("привет".into())).unwrap();
        for quiet in 11..=22 {
            u.checked += BLOCK;
            u.samples.resize(u.checked, 0.0);
            assert_eq!(u.observe(false), quiet == 22);
            u.preview(&tx);
        }
        assert!(rx.try_recv().is_err());
        assert_eq!(u.pending.unwrap().recv().unwrap().unwrap(), "привет");
    }

    #[test]
    fn resumed_speech_and_cancel_discard_old_replies() {
        let (tx, rx) = mpsc::sync_channel(1);
        let mut u = paused();
        u.preview(&tx);
        let first = rx.try_recv().unwrap();
        u.checked += BLOCK;
        assert!(!u.observe(true));
        assert!(first.reply.send(Ok("включи свет".into())).is_err());
        assert!(u.pending.is_none());
        u.checked += PREVIEW_PAUSE;
        u.samples.resize(u.checked, 0.0);
        u.last_voice = Some(Instant::now() - Duration::from_millis(320));
        u.preview(&tx);
        let next = rx.try_recv().unwrap();
        assert!(next.audio.len() > first.audio.len());
        drop(u);
        assert!(next.reply.send(Ok("отменено".into())).is_err());
    }

    #[test]
    fn preview_skips_bursts_busy_worker_and_long_recordings() {
        let (tx, _rx) = mpsc::sync_channel(0);
        let mut u = paused();
        u.preview(&tx);
        assert!(u.pending.is_none());
        let (tx, rx) = mpsc::sync_channel(1);
        u.last_voice = Some(Instant::now());
        u.preview(&tx);
        let mut long = utterance(&[0, 1, 2, 200], 211 * BLOCK);
        long.last_voice = paused().last_voice;
        long.preview(&tx);
        assert!(rx.try_recv().is_err());
    }
}
