// SPDX-License-Identifier: GPL-3.0-or-later
use serde_json::{Value, json};
use std::{
    fs::File,
    io::{self, BufRead, Read, Write},
    path::PathBuf,
};
use tinyasr::{Models, SAMPLE_RATE, Transcription, Vad, VadState};

const BLOCK: usize = 512;
const RATE: usize = SAMPLE_RATE as usize;
const PAUSE: usize = RATE * 700 / 1000;
const PRE_ROLL: usize = RATE / 4;
const SHORT_LEAD: usize = RATE / 2;
const SHORT_TAIL: usize = RATE * 80 / 1000;
const LONG_TAIL: usize = RATE * 160 / 1000;

struct Utterance {
    id: String,
    language: String,
    samples: Vec<f32>,
    state: VadState,
    checked: usize,
    voiced: Vec<usize>, // sample offsets of speech blocks
}
impl Utterance {
    fn push(&mut self, vad: &Vad, data: &[u8]) -> bool {
        self.samples.extend(
            data.chunks_exact(2)
                .map(|s| i16::from_le_bytes([s[0], s[1]]) as f32 / 32768.0),
        );
        while self.checked + BLOCK <= self.samples.len() {
            let pos = self.checked;
            self.checked += BLOCK;
            if vad.chunk(&mut self.state, &self.samples[pos..self.checked]) > 0.45 {
                self.voiced.push(pos);
            }
            if let Some(&last) = self.voiced.last()
                && self.checked - (last + BLOCK) >= PAUSE
            {
                if self.voiced.len() >= 4 {
                    return true;
                }
                self.voiced.clear();
            }
        }
        false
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

    fn finish(self, models: &Models) -> Result<String, String> {
        let Some((start, end, short)) = self.segment() else {
            return Ok(String::new());
        };
        let audio = &self.samples[start..end];
        if short {
            // File mode appends 800 ms of zeros, which can suppress a single
            // word. Give the encoder quiet left context instead, without
            // delaying the endpoint or replaying the command.
            let mut padded = vec![0.0; SHORT_LEAD];
            padded.extend_from_slice(audio);
            return models.decode_command(&padded, &self.language);
        }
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
                    engine = Some(models);
                }
                active = Some(Utterance {
                    id: req["session_id"].as_str().ok_or("session")?.to_owned(),
                    language: language.to_owned(),
                    samples: vec![],
                    state: VadState::new(),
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
                    finish = utterance.push(engine.as_ref().unwrap().detector(), &buf[..n]);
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
}
