- To run a built-in slash command on yourself (`/compact`, `/context`, `/clear`, `/mcp reconnect <server>`),
  make `gantline q [--then '<message>'] '<command>'` your last tool call, then end your turn. The command
  is typed after your turn ends. Don't wait or poll for it. Its outcome arrives with your next prompt as a
  line like `gantline: q3 /compact … done`. `--then` types its message only when the outcome is `done`.
- On `unconfirmed`, check `gantline status` and `gantline screen --region last` before you retry: the
  command may have run. On `expired` (the pane was never idle in time) or `rejected`, fix the cause before
  you queue it again. On `failed`, tell the user.
- `gantline q '! <command>'` runs a shell command in your own session after your turn ends, as if the
  user typed it. To leave one for the user to read and submit instead, add `--stage`: it is typed into
  your input box and never submitted, and its outcome is `staged`.
- To restart yourself, run `gantline restart`; to switch your own model, run `gantline model <name>`.
  Make it your last tool call too. The restart ends your background tasks, watches and `/loop`, and a
  follow-up message asks you to re-arm them, so note what was running before you restart.
- `gantline q` takes `/compact`, `/clear`, `/context`, `/reload-plugins`, `/mcp reconnect <server>`, `/color <color>`, and `/exit`
  (only when the user asked you to end the session; stop your background tasks first, or `/exit` asks the user
  what to do with them and waits; a dispatch message watch can stay, gantline ends it). It refuses
  other slash commands, since many open a dialog nothing would close; `--unchecked` queues one anyway. Never
  queue `/model` (it changes every new session's default); use `gantline model <name>`.
  Don't use `--pane` or `gantline say` on another pane unless the user asks.
- To read your own state, run `gantline status`. To read your screen, run `gantline screen`
  (`--region last`, `--find '<regex>'`). To read what a queued command printed, run
  `gantline q --show <id>`, or add `--screen` for what the pane showed when it finished.
