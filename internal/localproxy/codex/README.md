# Codex catalog instructions

`prompt.md` is derived from [openai/codex](https://github.com/openai/codex/blob/fe973433d0067549b7a9ac483af722466478017d/codex-rs/core/gpt_5_2_prompt.md), commit `fe973433d0067549b7a9ac483af722466478017d`, with line 1 neutralized to `a coding agent` and trailing whitespace normalized.

Codex-native model catalogs require an instruction template. Copilot Chat supplies this upstream prompt so models receive current `apply_patch` guidance without model-specific branding. Inference requests still preserve the client's instructions. The file is distributed under Apache-2.0; see `resources/licenses/codex/LICENSE` and `resources/licenses/codex/NOTICE` in the repository and packaged licenses.
