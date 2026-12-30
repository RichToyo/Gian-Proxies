## 5. First use

For OAuth or a Token Plan, run `mcode login --region cn` or `mcode login --region global` in the agent environment. Add `--no-browser` to print the sign-in link instead. The CLI also supports `mcode acp login`. For an API key, configure `MCODE_PROVIDER_API_KEY` as a secret, never a command line argument. Set the proxy selector `MCODE_REGION` to `global` or `cn` for explicit ACP authentication. API key authentication defaults to China; normal login uses the CLI's saved region.

## 6. HOME and isolation

Use a separate agent home per account. The default CLI data directory is `~/.minimax`. Gian sets `MINIMAX_DATA_DIR` to the selected home for the agent. The CLI owns credentials and can persist its selected API key there.

## 7. Reverse proxies and custom endpoints

Keep the Host loopback endpoint reachable. MCP headers are session credentials. Do not copy them into CLI arguments, prompts, diagnostics or project configuration.

## 8. Operational notes

Select a model before changing thinking effort or context window. Permission mode applies to the ACP process. Use `/btw` followed by a question after a reply has settled. A new native ID is reserved until the first prompt; Gian may recreate a missing empty session, never one with saved turns.
