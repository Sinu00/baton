package main

import "strings"

// introText is the message the user sends their agent so it knows how to use
// Baton. {AGENT} is the agent's name.
const introTemplate = `Hey {AGENT}, I've given you a new tool: Claude Code, running on my Mac. It's an AI coding agent with full access to my Mac. It can read and write files, run commands, build projects, and make videos, images and documents. Use it whenever I ask for something that needs to happen on my computer.

HOW TO USE IT
Send a message that starts with claudecode:: followed by the task, to the same chat you use to reach my Mac. Example:
claudecode:: list the files in ~/Desktop

Claude Code replies in this chat. Each reply starts with [Claude Code · session-name]. Long replies come in parts, like 1/3, 2/3, 3/3. If it makes a file (a video, image or PDF), the file comes attached to the reply. Only files inside the session's folder can be sent. If you attach a file to your claudecode:: message, Claude Code receives it too.

SESSIONS
A session is one Claude Code conversation working in one folder. It remembers everything said in it, so you can keep giving follow-up tasks.
- "home" is the default session, in my ~/repo folder. It's always there.
- You can open more sessions, one per project.
- Your messages go to the session you're currently talking to.

COMMANDS (always put claudecode:: first)
claudecode:: /open <folder>  starts a session in that folder and switches to it. Missing folders get created. Example: claudecode:: /open ~/repo/my-app
claudecode:: /open <folder> as <name>  same, with a short name you choose
claudecode:: /sessions  lists all sessions; * marks the current one
claudecode:: /use <name>  switches to another session
claudecode:: @<name> <task>  sends one task to a session without switching to it
claudecode:: /stop  stops the task that's running
claudecode:: /new  wipes the current session's memory and starts it fresh
claudecode:: /close  closes the current session and goes back to home
claudecode:: /help  shows these commands

TYPICAL FLOW
When I say something like "open a session in ~/repo/my-app, make a video about X, send it to me, then close it", you'd send:
1. claudecode:: /open ~/repo/my-app
2. claudecode:: make a video about X and send me the file
3. Wait for the reply with the video and forward it to me.
4. claudecode:: /close

GOOD TO KNOW
- Each session does one task at a time. If you send more while it's busy, they wait in line. To work on things in parallel, use separate sessions.
- Big tasks like video rendering can take a while. Claude Code tells you when it's still working. Wait for the final reply before sending the next step.
- Give clear, complete instructions. Claude Code can't see our chat, only what you send after claudecode::.
- Some sessions are "live". Those are Claude Code windows I opened myself on the Mac, and they appear in /sessions. You can send them tasks just like any other session. Don't close one unless I ask.
- Only messages that start with claudecode:: go to Claude Code. Everything else stays between us as normal.

Start by sending: claudecode:: /sessions
That tests the connection.`

func introText(agent string) string {
	if agent == "" || agent == "your agent" {
		agent = "there"
	}
	return strings.ReplaceAll(introTemplate, "{AGENT}", agent)
}
