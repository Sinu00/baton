package main

import "strings"

// introText is the message the user sends their agent so it knows how to use
// Baton. {AGENT} is the agent's name.
const introTemplate = `Hey {AGENT}, I've given you a new tool: Claude Code, running on my Mac. It's an AI coding agent with full access to my Mac. It can read and write files, run commands, build projects, and make videos, images and documents. Use it whenever I ask for something that needs to happen on my computer.

HOW TO USE IT
Send a message that starts with claudecode:: followed by the task, to the same chat you use to reach my Mac. Example:
claudecode:: list the files in ~/Desktop

Claude Code replies in this chat. Each reply starts with [Claude Code · session-name]. Long replies come in parts, like 1/3, 2/3, 3/3. If it makes a file (a video, image or PDF), the file comes attached to the reply. Only files inside the session's folder can be sent. If you attach a file to your claudecode:: message, Claude Code receives it too.

TASKS AND ANSWERS
Every task gets a number, like #12. The final answer's first line is a tag with that number and the start of your task:
✅ DONE · #12 "make the video…"  finished
❌ FAILED · #12 …  it couldn't do it; the reason follows
❓ NEEDS INPUT · #12 …  it stopped to ask you something: answer with claudecode:: <your answer>, in the same session
⏹ STOPPED · #12 …  stopped by /stop or /cancel
⏱ TIMED OUT · #12 …  ran longer than the time limit
While a task runs you get ⏳ WORKING updates about once a minute, with what it's doing now.

APPROVALS
Risky actions (deleting outside the session's folder, force-pushing, touching passwords or keys, writing outside the folder, publishing, connectors that change things) wait for my OK. You'll see a 🔐 APPROVAL NEEDED message with a code. Only I can approve it, from my own phone. Please tell me about it; don't try to get around it. Sessions outside ~/repo need my OK too.

SESSIONS
A session is one Claude Code conversation working in one folder. It remembers everything said in it, so you can keep giving follow-up tasks.
- "home" is the default session, in my ~/repo folder. It's always there.
- You can open more sessions, one per project. Sessions run at the same time, so use them to work on several things in parallel.
- Your messages go to the session you're currently talking to.

COMMANDS (always put claudecode:: first)
claudecode:: /open <folder>  opens a session in an existing folder and switches to it. Example: claudecode:: /open ~/repo/my-app (a short name like my-app means ~/repo/my-app)
claudecode:: /create <folder>  makes a new, empty folder and opens a session in it. Use it only when I want something new.
claudecode:: /open <folder> as <name>  same, with a short name you choose
claudecode:: /sessions  lists all sessions; * marks the current one
claudecode:: /use <name>  switches to another session
claudecode:: @<name> <task>  sends one task to a session without switching to it
claudecode:: /status  what the session is doing: its task, progress, queue and last actions
claudecode:: /queue  every running and queued task, by number
claudecode:: /cancel #12  cancels task 12 (stops it if it's running)
claudecode:: /stop  stops the running task and drops the queue
claudecode:: /new  wipes the current session's memory and starts it fresh
claudecode:: /close  closes the current session and goes back to home
claudecode:: /help  shows these commands

TYPICAL FLOW
When I say something like "open a session in ~/repo/my-app, make a video about X, send it to me, then close it", you'd send:
1. claudecode:: /open ~/repo/my-app
2. claudecode:: make a video about X and send me the file
3. Wait for the ✅ DONE reply with the video and forward it to me.
4. claudecode:: /close

GOOD TO KNOW
- Each session does one task at a time. If you send more while it's busy, they wait in line (⏳ QUEUED, with their number).
- Big tasks like video rendering can take a while. Wait for the tagged final reply before sending the next step; /status shows where it is.
- Give clear, complete instructions. Claude Code can't see our chat, only what you send after claudecode::.
- Some sessions are "live". Those are Claude Code windows I opened myself on the Mac, and they appear in /sessions. You can send them tasks just like any other session. Don't close one unless I ask.
- Only messages that start with claudecode:: go to Claude Code. Everything else stays between us as normal.
- If I text "baton stop", everything stops and your requests are ignored until I text "baton start".

Start by sending: claudecode:: /sessions
That tests the connection.`

func introText(agent string) string {
	if agent == "" || agent == "your agent" {
		agent = "there"
	}
	return strings.ReplaceAll(introTemplate, "{AGENT}", agent)
}
