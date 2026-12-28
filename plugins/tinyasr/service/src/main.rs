// SPDX-License-Identifier: GPL-3.0-or-later
use serde_json::{Value, json};
use std::{
    fs::{self, File},
    io::{self, BufRead, Read, Write},
    path::PathBuf,
};
use tinyasr::{Models, Transcription, Vad, VadState};

struct Utterance {
    id: String,
    language: String,
    samples: Vec<f32>,
    state: VadState,
    checked: usize,
    first: Option<usize>,
    last: usize,
    voiced: usize,
}
impl Utterance {
    fn push(&mut self, vad: &Vad, data: &[u8]) -> bool {
        self.samples.extend(
            data.chunks_exact(2)
                .map(|s| i16::from_le_bytes([s[0], s[1]]) as f32 / 32768.0),
        );
        while self.checked + 512 <= self.samples.len() {
            let pos = self.checked;
            self.checked += 512;
            if vad.chunk(&mut self.state, &self.samples[pos..self.checked]) > 0.45 {
                self.first.get_or_insert(pos);
                self.last = self.checked;
                self.voiced += 1;
            }
            if self.checked - self.last >= 11200 {
                if self.voiced >= 4 {
                    return true;
                }
                self.first = None;
                self.voiced = 0;
            }
        }
        false
    }

    fn finish(self, models: &Models) -> String {
        let Some(start) = self.first else {
            return String::new();
        };
        if self.voiced < 3 {
            return String::new();
        }
        let mut t = Transcription::new(models, &self.language, 1).unwrap();
        t.push(
            &self.samples[start.saturating_sub(4000)..(self.last + 2560).min(self.samples.len())],
        );
        t.finish();
        t.flatten()
            .map(|word| word.text)
            .collect::<Vec<_>>()
            .join(" ")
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
                    let vad = Vad::from_onnx(&fs::read(&path)?)?;
                    let mut models = Models::load_file(root.join("models/en-ru-uk.tzf"), path)?;
                    models.set_threads(3);
                    engine = Some((models, vad));
                }
                active = Some(Utterance {
                    id: req["session_id"].as_str().ok_or("session")?.to_owned(),
                    language: language.to_owned(),
                    samples: vec![],
                    state: VadState::new(),
                    checked: 0,
                    first: None,
                    last: 0,
                    voiced: 0,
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
                    finish = utterance.push(&engine.as_ref().unwrap().1, &buf[..n]);
                } else {
                    finish = true
                }
            }
            "stt.cancel" => active = None,
            "stop" => res = json!({"status":{"state":"stopped"}}),
            _ => res["error"] = json!("unknown method"),
        }
        if finish {
            let text = active.take().unwrap().finish(&engine.as_ref().unwrap().0);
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
