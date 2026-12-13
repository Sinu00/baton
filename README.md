<div align="center">

<img src="site/logo.svg" width="96" height="96" alt="Baton logo">

# Baton

**What if your AI agent could use your Claude Code?**

Baton lets the AI agent you text on iMessage (like Instinct) hand work to Claude Code on your Mac,<br>
and hand the finished work back in the same chat.

![macOS](https://img.shields.io/badge/macOS-only-120c08) ![iMessage](https://img.shields.io/badge/works%20over-iMessage-0a84ff) ![License: MIT](https://img.shields.io/badge/license-MIT-ff6a13)

[Website](https://baton.craftit.here) · [Quick start](#quick-start) · [How it works](#how-it-works) · [What you get](#what-you-get) · [Commands](#how-your-agent-uses-it) · [Security](#security)

</div>

---

You text your agent the way you always do: *"build a website for my mom's bakery"*. Your agent passes the job to Claude Code on your Mac. Claude Code builds it in the background, sends short updates while it works, and the result lands back in your chat.

Everything runs on your Mac. Baton needs no server and no account, and it only listens to the one chat you choose.

## Quick start

You need a Mac signed in to iMessage, [Claude Code](https://claude.com/claude-code) installed and logged in, and an AI agent you already text on iMessage.

**1. Paste one line in Terminal**

```bash
curl -fsSL https://raw.githubusercontent.com/Sinu00/baton/main/install.sh | bash
```

**2. Allow Full Disk Access**

System Settings opens by itself. Add `~/.baton/baton` to the list and switch it on. macOS requires this before any app can read Messages.

**3. Pick your agent**

Baton shows your recent iMessage chats and asks which one is your agent:

```
Which chat is your AI agent?
  1. +15555550100   them: "Morning! Anything you need today?"   2 min ago
  2. sam@example.com   you: "see you at 6"   3 h ago
Type a number 1-2 (q to quit): 1
What is your agent called? (Enter to skip): Instinct
Text the welcome message to +15555550100 now, so it knows how to use Baton? [Y/n]:
```

Press Enter and Baton texts your agent the welcome message from your own Messages. The first time, macOS asks whether Baton may control Messages: click **OK**.

That's it. Ask your agent for something that needs your Mac.

### Or ask Claude Code to set it up

Open Claude Code and paste this:

```
Set up Baton on this Mac: https://github.com/Sinu00/baton

1. Run: curl -fsSL https://raw.githubusercontent.com/Sinu00/baton/main/install.sh | bash
   Give it a 6 minute timeout. It opens System Settings: tell me to add ~/.baton/baton
   under Full Disk Access, and wait for me to do it.
2. It prints my recent iMessage chats. Ask me which one is my AI agent and what it is called.
3. Ask me before texting anyone, then run the "baton setup --handle ... --name ... --send-intro"
   command it printed, with my answers.
4. Run ~/.baton/baton status and tell me whether everything is working.
```

When a program runs the installer, Baton lists the chats without any message text and waits for your answer through Claude Code.

<details>
<summary>Other ways to install</summary>

Skip the question by naming your agent yourself. Use its phone number or email exactly as Messages shows it:

```bash
curl -fsSL https://raw.githubusercontent.com/Sinu00/baton/main/install.sh | bash -s -- --handle +15555550100 --name Instinct --send-intro
```

Build from source (needs Go 1.26):

```bash
git clone https://github.com/Sinu00/baton && cd baton
make install
```

To send the welcome message yourself, run `baton intro` and send your agent the text it prints.

</details>

## How it works

```mermaid
sequenceDiagram
    participant You
    participant Agent as Your agent
    participant Baton as Baton (your Mac)
    participant CC as Claude Code
    You->>Agent: "make a 30s video about black holes"
    Agent->>Baton: claudecode:: make a 30s video about black holes
    Baton->>CC: runs the task in a session
    CC-->>Baton: ⏳ progress, about once a minute
    Baton-->>Agent: ⏳ WORKING · #12 · rendering…
    CC->>Baton: done + video.mp4
    Baton->>Agent: ✅ DONE · #12 + video.mp4
    Agent->>You: "Here's your video"
```

Your agent sends an iMessage that starts with `claudecode::`. Baton, a small background program on your Mac, sees it in Messages, runs Claude Code, and replies through the Messages app with the answer and any files.

## What you get

| | |
|---|---|
| **Sessions per project** | Your agent can open a Claude Code session in any folder, give it tasks, switch between sessions and close them. Each session remembers its conversation, and several run at the same time. |
| **Files both ways** | Claude Code sends back videos, images, PDFs and any other file up to 100 MB from the session's folder. Files your agent attaches reach Claude Code too. |
| **Works while you're away** | Background sessions need no window. Baton starts when you log in. |
| **Live sessions** | Run `baton live` in a project and watch your agent's tasks arrive in a Claude Code window you can type in. |
| **Clear answers** | Every task gets a number (`#12`) and ends with `✅ DONE`, `❌ FAILED`, `❓ NEEDS INPUT`, `⏹ STOPPED` or `⏱ TIMED OUT`. When Claude needs a decision, it asks instead of guessing. |
| **Live progress** | A `⏳ WORKING` update about once a minute says what Claude is doing. `/status` and `/queue` show where things are at any time. |
| **Your approval for risky actions** | Writing outside the session's folder asks once per folder; force-pushing, `sudo`, secrets, publishing and similar actions always wait until *you* text `approve <code>` from your own phone. Your agent can't approve. |
| **A stop switch only you can use** | Text `baton stop` in the chat and everything stops until you text `baton start`. |
| **Survives restarts** | Requests sent while Baton was off are picked up when it starts again (if they're less than 10 minutes old). Interrupted tasks are reported, not lost silently. |
| **Guard rails** | One chat only. One task at a time per session. A task stops after 3 hours. Baton pauses after 60 requests in an hour, so a runaway loop can't keep going. |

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
| `claudecode:: @~/repo/app <task>` | Sends one task to the session in that folder, and opens one there if there's none (quote a folder with spaces: `@"~/My App" <task>`) |
| `claudecode:: /status [name]` | What a session is doing: its task, progress, queue and last 3 actions |
| `claudecode:: /queue` | Every running and queued task, by number |
| `claudecode:: /cancel #12` | Cancels task 12, or stops it if it's running |
| `claudecode:: /stop` | Stops the running task and drops any queued ones |
| `claudecode:: /new` | Wipes the current session's memory and starts it fresh |
| `claudecode:: /close` | Closes the session and goes back to `home` |
| `claudecode:: /kill <name>` | Ends that session now: stops its task and everything it started, drops its queue, refuses its pending approvals and closes it |
| `claudecode:: /help` | Shows these commands |

`home` is always there. It runs in `~/repo` (created at setup if it's missing), or the folder you set with `--dir`.

Replies start with `[Claude Code · <session>]`. The final answer to a task starts with its tag and number, like `✅ DONE · #12 “make the video…”`. Long replies arrive in parts. A message sent while a session is busy is either queued, with a reply giving its place in line and what's running (`⏳ QUEUED · #13 … number 2 in line`), or refused out loud (`⛔ NOT RUN`, when the queue is full, Baton is paused or the hourly limit is hit). The running task doesn't see queued messages, so to work on several things at once, use separate sessions.

## Approvals and the stop switch

Baton runs Claude Code with a hook in front of every action. Ordinary work goes straight through. What needs approval is decided by what the action does: Baton reads each shell command (the program, its subcommand, its arguments and the paths they point to, from the folder it runs in), so text in quotes, here-documents or `node -e` code never trips it. When an action needs approval, Baton texts the chat:

```
🔐 APPROVAL NEEDED · #12 · Claude Code wants to run: rm -rf ~/Documents/old
Why: it deletes ~/Documents/old, outside the session's folder.
To allow it, the Mac's owner replies in this chat from their own phone or Mac: approve 4821
To refuse: deny 4821
```

Only a message *you* send counts, because Baton reads it from your side of the conversation. Your agent can see the code but can't approve. With no answer in 20 minutes, the action is refused. Claude is told not to look for a way around a refusal: it finishes what it can and says what was blocked.

- Reading, anywhere: never asks (except private data, below).
- Writing inside the session's folder, or in temporary folders: never asks.
- The first write to a folder outside it asks once. Approving lets that session write anywhere in that folder (or the git repository it's in) until the session is closed or killed. A broad folder, like your home folder itself, is never granted whole: only the one file.
- Always asks, every time, whatever was approved before: `rm -rf` outside the project (or of the project itself), `git push --force`, `sudo`, anything under `~/.ssh` or another credentials store or file (`~/.aws`, `~/.gnupg`, `id_rsa`, `.netrc`, `credentials.json`, the keychain, Messages, `~/.baton`…), `curl` or `wget` piped to a shell, publishing packages, and anything that spends money or sends data out (uploads and POSTs to other machines, `ssh`, `scp`, AppleScript, connector tools that aren't read-only), along with system settings, background services and scheduled jobs.

Opening a session outside the `home` folder asks too.

Texting these in the chat with your agent, from your own phone or Mac:

| Message | What it does |
|---|---|
| `approve 4821` / `deny 4821` | Answers an approval |
| `baton stop` | Stops every task, drops every queue, refuses pending approvals, forgets folder grants and pauses Baton. It stays paused after a restart |
| `baton kill <name>` | Ends one session now, like `/kill` |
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
baton setup [options]        set up, or change settings (run it again any time)
baton intro                  print the welcome message for your agent
baton live                   open Claude Code here, connected to your agent
baton status                 settings, sessions, and whether Messages is readable
baton logs                   follow the log
baton stop | start           pause or resume the background service
baton uninstall              remove Baton
```

Setup options:

| Option | Default | |
|---|---|---|
| `--handle` | asks you | Your agent's phone number or email. Without it, setup lists your recent iMessage chats and asks. Repeat it, or separate several with commas, to allow more than one |
| `--pick` | | Choose the agent again from the list |
| `--send-intro` | asks you | Text the welcome message to the agent from your Messages |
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
- It reads `chat.db` read-only, and only new messages: after a restart it picks up where it stopped, and nothing older than that. The one exception is setup: to ask which chat is your agent, it reads who your most recent iMessage chats are with and the first few words of the newest message in each. That list stays in `~/.baton`, readable by you only, and is deleted once you choose. When a program runs setup for you, the message text isn't shown to it.
- Its settings and session list stay in `~/.baton`, readable by you only. The socket for live sessions and approvals is there too. Claude Code needs your approval to touch `~/.baton`.
- What you send Claude Code goes to Anthropic like any other Claude Code use. Nothing goes anywhere else.

## Troubleshooting

- **No replies.**
  - Run `baton status`, then `baton logs`.
  - Check that the handle matches what Messages shows for your agent, such as `+15555550100` rather than `(555) 555-0100`.
  - Picked the wrong chat? Run `baton setup --pick` to choose again.
- **"No iMessage chats found".** Text your agent once from the Messages app on this Mac, then run `baton setup` again. Baton ignores SMS (green bubbles).
- **"can't read Messages".** Full Disk Access is off. macOS ties it to the exact binary, so every update to Baton needs it granted again: remove `baton` from the list and add `~/.baton/baton` again.
- **"Claude Code didn't answer: Not logged in".** Run `claude` in Terminal once and log in.
- **Messages asks again and again to allow control.** Allow it under System Settings → Privacy & Security → Automation → baton → Messages.

## License

[MIT](LICENSE)
