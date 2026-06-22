//! Zed extension glue for HolyC.
//!
//! The grammar (highlighting/outline/indent) is declared in `extension.toml` and
//! needs no code. This module exists only to launch the `holyc-lsp` language
//! server, which drives the `solomon/hcc` front end for live diagnostics, an
//! outline, hover, and completion.

use zed_extension_api::{self as zed, settings::LspSettings, LanguageServerId, Result};

const SERVER_NAME: &str = "holyc-lsp";

struct HolyCExtension;

impl zed::Extension for HolyCExtension {
    fn new() -> Self {
        HolyCExtension
    }

    fn language_server_command(
        &mut self,
        _language_server_id: &LanguageServerId,
        worktree: &zed::Worktree,
    ) -> Result<zed::Command> {
        // An explicit override from the user's Zed settings wins, e.g.:
        //   "lsp": { "holyc-lsp": { "binary": {
        //       "path": "/abs/path/to/holyc-lsp", "arguments": ["-target", "..."] } } }
        let binary = LspSettings::for_worktree(SERVER_NAME, worktree)
            .ok()
            .and_then(|settings| settings.binary);
        let configured_path = binary.as_ref().and_then(|b| b.path.clone());
        let configured_args = binary.and_then(|b| b.arguments.clone());

        // Otherwise find `holyc-lsp` on PATH (e.g. installed via `go install`).
        let command = match configured_path {
            Some(path) => path,
            None => worktree.which(SERVER_NAME).ok_or_else(|| {
                "holyc-lsp not found on PATH. Build it from the solomon repo with \
                 `go install ./lsp/cmd/holyc-lsp` (puts it in $GOBIN), or set \
                 lsp.holyc-lsp.binary.path in your Zed settings to an absolute path."
                    .to_owned()
            })?,
        };

        Ok(zed::Command {
            command,
            args: configured_args.unwrap_or_default(),
            env: Vec::new(),
        })
    }
}

zed::register_extension!(HolyCExtension);
