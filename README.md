# Baton

**Let your AI agent use Claude Code on your Mac, over iMessage.**

If you have an AI agent that texts you on iMessage (like Instinct), Baton gives it a new tool: Claude Code running on your Mac. Your agent sends a message that starts with `claudecode::`. Claude Code does the work on your Mac. The answer, along with any files it made, goes back to your agent in the same chat.

```
You ──"make a 30s video about black holes"──▶ Your agent
Your agent ──"claudecode:: /open ~/videos"───▶ iMessage ──▶ Baton on your Mac ──▶ Claude Code
Your agent ◀──"[Claude Code · videos] Done." + video.mp4 ── iMessage ◀── Baton ◀──┘
```

Everything happens on your Mac. Baton reads new messages from your agent's number, runs Claude Code, and replies through the Messages app. It needs no server and no account. Only iMessages from the number you set up are read.

## What it can do

- **Sessions per project.** Your agent can open a Claude Code session in any folder, give it tasks, switch between sessions and close them, all from iMessage. Each session remembers its conversation.
- **Files both ways.** Claude Code can send back videos, images, PDFs and any other file up to 100 MB, as long as it's inside the session's folder. Files your agent attaches reach Claude Code too.
- **Live sessions.** Run `baton live` in a project and the Claude Code window in your terminal joins in. You watch your agent's tasks arrive and see Claude work on them.
- **Background sessions.** These run without a window, so they also work while you're away from the Mac.
- **Guard rails.**
  - Only your agent's number can use Baton.
  - Each session does one task at a time.
  - `/stop` stops the task that's running.
  - A task stops after 3 hours.
  - Baton pauses after 60 requests in an hour, so a runaway loop can't keep going.

## Requirements

- A Mac with Messages signed in to iMessage.
- [Claude Code](https://claude.com/claude-code), installed and logged in. Running `claude` in Terminal should work.
- An AI agent that you talk to over iMessage. You need its phone number or email address.

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/Sinu00/baton/main/install.sh | bash -s -- --handle +15555550100 --name Instinct
```

Use your agent's phone number or email address, exactly as the Messages app shows it.

Or build it from source, which needs Go 1.26:

```bash
git clone https://github.com/Sinu00/baton && cd baton
make install ARGS="--handle +15555550100 --name Instinct"
```

Setup does four things:
1. Copies Baton to `~/.baton/baton`.
2. Starts it in the background. It also starts when you log in.
3. Walks you through giving it **Full Disk Access**, which macOS requires before any app can read Messages. Add `~/.baton/baton` under System Settings → Privacy & Security → Full Disk Access.
4. Checks that it can read your messages.

Baton then has to teach your agent how to use it. Run:

```bash
baton intro
```

Send the text it prints to your agent. The first time Baton replies, macOS asks whether Baton may control Messages. Click **OK**.

## How your agent uses it

Every message for Claude Code starts with `claudecode::`. Anything else your agent sends stays a normal chat.

| Message | What it does |
|---|---|
| `claudecode:: <task>` | Sends the task to the current session |
| `claudecode:: /open ~/repo/app` | Opens a session in that folder (creating the folder if needed) and switches to it. A relative path like `app` starts in the `home` session's folder |
| `claudecode:: /open ~/repo/app as app` | Same, with a name you choose |
| `claudecode:: /sessions` | Lists the sessions; `*` marks the current one |
| `claudecode:: /use <name>` | Switches to another session |
| `claudecode:: @<name> <task>` | Sends one task to a session without switching to it |
| `claudecode:: /stop` | Stops the running task and drops any queued ones |
| `claudecode:: /new` | Wipes the current session's memory and starts it fresh |
| `claudecode:: /close` | Closes the session and goes back to `home` |
| `claudecode:: /help` | Shows these commands |

`home` is always there. It runs in `~/repo` (created at setup if it's missing), or the folder you set with `--dir`.

Replies start with `[Claude Code · <session>]`. Long replies arrive in parts. Messages sent while a session is busy wait in line, so to work on several things at once, use separate sessions.

## Live sessions

In a terminal, in any project folder:

```bash
baton live
```

This opens Claude Code connected to your agent. Claude Code asks you to confirm loading the development channel, so choose **"I am using this for local development"**. The session becomes the current one. Your agent's messages show up in the window, and Claude replies to your agent through Baton's `reply` tool. You can keep typing in the window yourself.

When you quit Claude Code, your agent's messages go back to `home`. `/close` from your agent disconnects the session, and the window stays open.

Live sessions use Claude Code [channels](https://code.claude.com/docs/en/channels), which are a research preview.

## Commands on the Mac

```
baton setup --handle H [--name N] [--dir PATH] ...   set up, or change settings (run it again any time)
baton intro                  print the message to send your agent
baton live                   open Claude Code here, connected to your agent
baton status                 settings, sessions, and whether Messages is readable
baton logs                   follow the log
baton stop | start           pause or resume the background service
baton uninstall              remove Baton
```

Setup options:

| Option | Default | |
|---|---|---|
| `--handle` | (required) | Your agent's phone number or email. Repeat it, or separate several with commas, to allow more than one |
| `--name` | `your agent` | What Claude calls your agent |
| `--dir` | `~/repo` | The `home` session's folder, where relative `/open` paths start |
| `--permission-mode` | `bypassPermissions` | Claude Code's permission mode (`default`, `acceptEdits`, `plan`, `bypassPermissions`). The default gives full access with no prompts, because nobody is at the keyboard to answer them |
| `--timeout` | `180` | Minutes before a background task is stopped |
| `--max-per-hour` | `60` | Pause after this many requests in an hour (`-1` for no limit) |
| `--claude` | found automatically | Path to the `claude` binary |

## Security

With the default permission mode, **whoever controls your agent controls your Mac**. Claude Code can read, write and run anything your user account can. Only use Baton with an agent you trust. If you want Claude to ask before risky actions, pick a stricter `--permission-mode`. Keep in mind that nobody will be there to answer.

- Baton only acts on iMessages from the handles you set up. It ignores your own messages and everyone else's. SMS is ignored even from the same number, because an SMS sender can be faked.
- Claude Code can only send back files inside the session's folder, after following symlinks, so a request can't send something like `~/.ssh/id_rsa`. This guards against mistakes and simple tricks, not against a determined attacker: with full access, Claude Code could still copy a file into the folder first.
- The `home` session runs in `~/repo`, not your whole home folder. This is only where Claude Code starts, not a sandbox: with `bypassPermissions` it can still reach anything your account can.
- It reads `chat.db` read-only, and only messages that arrive after it starts.
- Its settings and session list stay in `~/.baton`, readable by you only. The socket for live sessions is there too.
- What you send Claude Code goes to Anthropic like any other Claude Code use. Nothing goes anywhere else.

## Troubleshooting

- **No replies.**
  - Run `baton status`, then `baton logs`.
  - Check that the handle matches what Messages shows for your agent, such as `+15555550100` rather than `(555) 555-0100`.
- **"can't read Messages".** Full Disk Access is off. macOS ties it to the exact binary, so every update to Baton needs it granted again: remove `baton` from the list and add `~/.baton/baton` again.
- **"Claude Code didn't answer: Not logged in".** Run `claude` in Terminal once and log in.
- **Messages asks again and again to allow control.** Allow it under System Settings → Privacy & Security → Automation → baton → Messages.

## License

MIT
