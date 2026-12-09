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
- **Background sessions.** These run without a window, so they also work while you're away from the Mac. Several sessions run at the same time.
- **Numbered tasks with clear answers.** Every task gets a number (`#12`). The answer's first line says how it went: `✅ DONE`, `❌ FAILED`, `❓ NEEDS INPUT`, `⏹ STOPPED` or `⏱ TIMED OUT`. When Claude needs a decision, it asks instead of guessing, and your agent's answer continues the same conversation.
- **Live progress.** While a task runs, your agent gets a `⏳ WORKING` update about once a minute with what Claude is doing ("step 2 of 4, running the build"). `/status` and `/queue` show where things are at any time.
- **Your approval for risky actions.** Deleting outside the session's folder, force-pushing, touching secrets, writing outside the folder, publishing, and connectors that change things wait until *you* text `approve <code>` from your own phone. Your agent can't approve.
- **A stop switch only you can use.** Text `baton stop` in the chat with your agent and everything stops until you text `baton start`.
- **Survives restarts.** Requests sent while Baton was off are picked up when it starts again (if they're less than 10 minutes old), and tasks that a restart interrupted are reported, not lost silently.
- **Guard rails.**
  - Only your agent's number can use Baton.
  - Each session does one task at a time.
  - `/stop` or `/cancel #n` stops a task, along with everything it started (builds, ffmpeg, servers).
  - A task stops after 3 hours.
  - Baton pauses after 60 requests in an hour, so a runaway loop can't keep going. `/stop`, `/status` and `/queue` still work then.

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
| `claudecode:: /open ~/repo/app` | Opens a session in an existing folder and switches to it. A relative path like `app` starts in the `home` session's folder. A folder that doesn't exist isn't created: Baton suggests close matches |
| `claudecode:: /create ~/repo/new-app` | Makes a new, empty folder and opens a session in it |
| `claudecode:: /open ~/repo/app as app` | Same as `/open`, with a name you choose |
| `claudecode:: /sessions` | Lists the sessions; `*` marks the current one |
| `claudecode:: /use <name>` | Switches to another session |
| `claudecode:: @<name> <task>` | Sends one task to a session without switching to it |
| `claudecode:: /status [name]` | What a session is doing: its task, progress, queue and last 3 actions |
| `claudecode:: /queue` | Every running and queued task, by number |
| `claudecode:: /cancel #12` | Cancels task 12, or stops it if it's running |
| `claudecode:: /stop` | Stops the running task and drops any queued ones |
| `claudecode:: /new` | Wipes the current session's memory and starts it fresh |
| `claudecode:: /close` | Closes the session and goes back to `home` |
| `claudecode:: /help` | Shows these commands |

`home` is always there. It runs in `~/repo` (created at setup if it's missing), or the folder you set with `--dir`.

Replies start with `[Claude Code · <session>]`. The final answer to a task starts with its tag and number, like `✅ DONE · #12 “make the video…”`. Long replies arrive in parts. Messages sent while a session is busy wait in line (`⏳ QUEUED · #13`), so to work on several things at once, use separate sessions.

## Approvals and the stop switch

Baton runs Claude Code with a hook in front of every action. Ordinary work goes straight through. When an action looks risky, Baton texts the chat:

```
🔐 APPROVAL NEEDED · #12 · Claude Code wants to run: rm -rf ~/Documents/old
Why: it deletes ~/Documents/old, outside the session's folder.
To allow it, the Mac's owner replies in this chat from their own phone or Mac: approve 4821
To refuse: deny 4821
```

Only a message *you* send counts, because Baton reads it from your side of the conversation. Your agent can see the code but can't approve. With no answer in 20 minutes, the action is refused. Claude is told not to look for a way around a refusal: it finishes what it can and says what was blocked.

What asks first: deleting outside the session's folder (or a whole folder inside it, other than things like `node_modules` and `dist`), writing or moving files outside it, `git push --force`, `git reset --hard`, `git clean`, deleting branches, `sudo`, reading or changing secrets (`~/.ssh`, `~/.aws`, the keychain, Messages, `~/.baton`), AppleScript, `curl … | sh`, uploads, `ssh`, publishing packages, system settings, scheduled jobs, and connector (MCP) tools that aren't read-only. Opening a session outside the `home` folder asks too.

Texting these in the chat with your agent, from your own phone or Mac:

| Message | What it does |
|---|---|
| `approve 4821` / `deny 4821` | Answers an approval |
| `baton stop` | Stops every task, drops every queue, refuses pending approvals and pauses Baton. It stays paused after a restart |
| `baton start` | Resumes |
| `baton status` | Shows what's going on |

Turn approvals off with `baton setup --approvals off`. Live sessions don't ask: you're at that window.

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
| `--approvals` | `risky` | `risky`: risky actions wait for your `approve <code>`. `off`: nothing asks |
| `--claude` | found automatically | Path to the `claude` binary |

## Security

With the default permission mode, Claude Code can read, write and run anything your user account can. Approvals put **you** between your agent and the riskiest actions, so a tricked or confused agent can't delete your files, push over your history or send your keys away without your OK. They are a safety net, not a sandbox: they recognize risky actions by pattern, and a program with full access on the same Mac could get around any check. Only use Baton with an agent you trust.

- Baton only acts on iMessages from the handles you set up. It ignores your own messages and everyone else's. SMS is ignored even from the same number, because an SMS sender can be faked.
- Claude Code can only send back files inside the session's folder, after following symlinks, so a request can't send something like `~/.ssh/id_rsa`. This guards against mistakes and simple tricks, not against a determined attacker: with full access, Claude Code could still copy a file into the folder first.
- The `home` session runs in `~/repo`, not your whole home folder. This is only where Claude Code starts, not a sandbox: with `bypassPermissions` it can still reach anything your account can.
- It reads `chat.db` read-only, and only new messages: after a restart it picks up where it stopped, and nothing older than that.
- Its settings and session list stay in `~/.baton`, readable by you only. The socket for live sessions and approvals is there too. Claude Code needs your approval to touch `~/.baton`.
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
