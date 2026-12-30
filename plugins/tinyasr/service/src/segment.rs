// SPDX-License-Identifier: GPL-3.0-or-later
// Included in the pinned engine's file module by build.py. Keep access to
// TinyASR internals here so the service never loads a second Silero model.
impl Models {
    pub fn detector(&self) -> &crate::Vad {
        &self.vad
    }

    pub const COMMAND_LIMIT: usize = CAP as usize;

    pub const INTERACTIVE_LIMIT: usize = 6 * crate::SAMPLE_RATE as usize;

    pub fn command_beam(short: bool, samples: usize) -> usize {
        if short {
            crate::DEFAULT_BEAM
        } else if samples <= Self::INTERACTIVE_LIMIT {
            // A small shift relative to the 40 ms frame grid can flip an
            // early greedy token. Keep alternatives until later context
            // resolves it, without running the encoder a second time.
            8
        } else {
            // Bound decoder work for longer recordings.
            1
        }
    }

    /// One encoder pass for a bounded utterance with a known endpoint.
    pub fn decode_command(
        &self,
        mut audio: Vec<f32>,
        language: &str,
        short: bool,
    ) -> Result<String, String> {
        let lang = self.one_lang(language)?;
        // Measure the same crop in preview and finish, before right padding.
        let beam = Self::command_beam(short, audio.len());
        if !short {
            // Preserve the file decoder's final frame alignment and right context.
            let frame = FR as usize;
            audio.resize(
                audio.len().div_ceil(frame) * frame + crate::session::TAIL,
                0.0,
            );
        }
        Ok(self.with_threads(|| {
            let tokens = self.asr.full(&audio, lang, beam, false, None);
            words(&self.asr.pieces, &tokens, 0.0)
                .into_iter()
                .map(|word| show_quotes(word.w, &self.asr.langs[lang]))
                .collect::<Vec<_>>()
                .join(" ")
        }))
    }
}

impl<'m> Transcription<'m> {
    /// Keep the engine's long-form segmentation and punctuation. Seed every
    /// 40 ms frame from the service's 32 ms speech blocks, including pauses,
    /// so heard_to() has no audio left to classify after the crop.
    pub fn from_detected(
        models: &'m Models,
        language: &str,
        audio: &[f32],
        offset: usize,
        voiced: &[usize],
    ) -> Result<Self, String> {
        let mut t = Self::new(models, language, 1)?;
        t.push(audio);
        t.finish();
        t.vf.resize(t.total_frames(), false);
        for &pos in voiced {
            let Some(start) = pos
                .checked_sub(offset)
                .filter(|&s| s.checked_add(CHUNK).is_some_and(|end| end <= audio.len()))
            else {
                return Err("speech block outside segment".into());
            };
            let first = start / FR as usize;
            let last = (start + CHUNK - 1) / FR as usize;
            t.vf[first..=last].fill(true);
        }
        t.vad_done = t.audio.len();
        Ok(t)
    }
}
