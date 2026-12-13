"use strict";

const REPO = "Sinu00/baton";
// The repo is private for now, so GitHub answers 404 to visitors. While this is
// false the page asks GitHub for nothing: no star counts, no release list, and so
// no "couldn't reach GitHub" line. Set it to true when the repo goes public and
// all of it comes back as it was.
const REPO_PUBLIC = false;

const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];
const clamp = (v, a = 0, b = 1) => Math.min(b, Math.max(a, v));
const seg = (p, a, b) => clamp((p - a) / (b - a));
const lerp = (a, b, t) => a + (b - a) * t;
const inOut = t => (t < .5 ? 4 * t * t * t : 1 - Math.pow(-2 * t + 2, 3) / 2);
const out = t => 1 - Math.pow(1 - t, 3);
const back = t => { const c = 1.5; return 1 + (c + 1) * Math.pow(t - 1, 3) + c * Math.pow(t - 1, 2); };
const band = (p, a, b, c, d) => seg(p, a, b) * (1 - seg(p, c, d));

// The story moves only when you scroll, so it plays even with Reduce Motion on.
// What Reduce Motion turns off is motion nobody asked for: bobbing, floating, packets.
const calm = matchMedia("(prefers-reduced-motion: reduce)").matches;

/* ---------- Elements ---------- */

const story = $("#story");
const stage = $("#stage");
const bar = $("#bar");
const hero = $('[data-el="hero"]');
const specs = $$('[data-el="spec"]');
const wordmark = $(".wordmark");
const cue = $(".scroll-cue");
const agents = $$("[data-agent]");
const robot = $("#robot");
const wave = $(".pose.wave");
const tap = $(".pose.tap");
const halo = $(".halo");
const chip = $(".chip.mcp");
const mac = $("#mac");
const desk = $("#desk");
const capsBox = $(".captions");
const caps = $$(".cap");
const chapters = $(".chapters");
const chapLis = $$(".chapters li");
const wires = $("#wires");
const cursor = $("#cursor");
const ripple = $("#ripple");
const sheet = $("#sheet");
const typed = $("#typed");
// On the Mac: the agent's claudecode:: message, Claude Code's prompt and
// Send back button, and the ✅ DONE reply that lands in the chat.
const doneMsg = $("#doneMsg");
const phone = $("#phone");
const phoneMsgs = $$("[data-ph]");
const taskMsg = $("#taskMsg");
const btnSend = $(".sheet-btns .primary");
const field = $(".field .input");
const logs = $$("[data-log]").map(ol => [...ol.children]);
const mobileLog = $(".mobile-log");
const TITLE = "build a website for my mom’s bakery";

/* ---------- Wires: one path and two packets per agent ---------- */

const NS = "http://www.w3.org/2000/svg";
const lines = agents.map(() => {
  const path = document.createElementNS(NS, "path");
  path.setAttribute("pathLength", "1");
  path.style.strokeDasharray = "1";
  wires.append(path);
  const dots = [0, 1].map(() => {
    const c = document.createElementNS(NS, "circle");
    c.setAttribute("r", "4");
    wires.append(c);
    return c;
  });
  return { path, dots };
});

/* ---------- Layout ---------- */

let W = 0, H = 0, mobile = false;
// The part of the 1440 × 900 desk a phone shows: the chat with the agent.
const VIEW = { x: 523, w: 560, h: 540, y: 70, yMax: 150, bottom: 700, top: 166 };
const L = {};

function layout() {
  W = stage.clientWidth;
  H = stage.clientHeight;
  mobile = W < 760;
  wires.setAttribute("viewBox", `0 0 ${W} ${H}`);

  // The Mac's natural size is its final size: it covers the stage on
  // desktop and fits the width on phones. It scales down for the way in.
  // On phones the screen is taller and shows only the chat, so it can be read.
  const sw = mobile ? W - 12 : Math.max(W, H * 1.6);
  // It sits between the caption (top) and the log (bottom); on short phones
  // the desk shrinks a little so the whole exchange still fits.
  const sh = mobile ? Math.min(sw * 1.2, H - VIEW.top - mobileLog.offsetHeight - 28) : sw / 1.6;
  const ds = mobile ? Math.min(sw / VIEW.w, sh / VIEW.h) : sw / 1440;
  const bezel = Math.max(6, sw * 0.014);
  const lw = sw + bezel * 2;
  const lh = sh + bezel * 2;
  const macY = VIEW.top + lh / 2;
  mac.style.width = `${lw}px`;
  mac.style.height = `${lh}px`;
  mac.style.setProperty("--bezel", `${bezel}px`);
  mac.style.setProperty("--lidr", `${bezel * 2.2}px`);
  desk.style.setProperty("--ds", ds);
  desk.style.setProperty("--dx", mobile ? `${-(VIEW.x - (sw / ds - VIEW.w) / 2) * ds}px` : "0px");
  desk.style.setProperty("--dy", mobile ? `${-clamp(VIEW.bottom - sh / ds, VIEW.y, VIEW.yMax) * ds}px` : "0px");
  L.mac = {
    lw, lh,
    s0: mobile ? .9 : Math.min(W * .66, 1000) / lw,
    s1: Math.min(W * .74 / lw, H * .7 / lh),
    smallY: mobile ? macY : H * .55,
    finalY: mobile ? macY : -bezel + lh / 2,
  };

  // The camera on desktop: three shots of the Mac, in its own (unscaled) pixels.
  // f is the point to centre, k the zoom, s where on the stage it goes. The
  // phone hangs below the lid, so the wide shot frames both.
  L.cam = null;
  if (!mobile) {
    const ds = sw / 1440;
    const phoneBottom = phone.offsetTop + phone.offsetHeight;
    const win = { x: bezel + 685 * ds, y: bezel + 389 * ds, w: 770 * ds, h: 662 * ds };
    L.cam = {
      phone: { f: [phone.offsetLeft + phone.offsetWidth / 2, phone.offsetTop + phone.offsetHeight / 2], k: Math.min(1.5, H * .82 / phone.offsetHeight), s: [W * .5, H * .52] },
      chat: { f: [win.x, win.y], k: Math.min(1.12, H * .88 / win.h, W * .86 / win.w), s: [W * .5, H * .53] },
      wide: { f: [lw / 2, phoneBottom / 2], k: Math.min(1, W * .94 / lw, H * .9 / phoneBottom), s: [W * .5, H * .52] },
    };
  }

  // Robot keyframes: hero, the middle of the story, and beside the Mac.
  const base = mobile ? H * .27 : H * .56;
  robot.style.setProperty("--rh", `${base}px`);
  // On phones the robot ends in the gap between the Mac and the tool log.
  const macBottom = macY + lh / 2 + bezel * 2;
  const logTop = H - 16 - mobileLog.offsetHeight;
  const endH = mobile ? clamp(logTop - macBottom - 12, H * .1, H * .24) : H * .46;
  const tapW = endH * (830 / 850);
  // On phones the hero robot takes whatever room is left under the copy.
  const copyBottom = hero.offsetTop + hero.offsetHeight;
  const heroH = clamp(H - copyBottom - 20, H * .16, H * .36);
  L.robot = {
    base,
    hero: mobile ? { x: W * .5, y: copyBottom + 8 + heroH / 2, h: heroH } : { x: W * .565, y: H * .53, h: H * .68 },
    mid: mobile ? { x: W * .5, y: H * .545, h: base } : { x: W * .5, y: H * .52, h: base },
    end: mobile
      ? { x: W * .3, y: (macBottom + logTop) / 2, h: endH }
      : { x: tapW * .5 + Math.max(10, W * .02), y: H - endH * .5 - H * .03, h: endH },
  };

  L.agents = agents.map(el => {
    const from = Number(getComputedStyle(el).getPropertyValue("--from")) || 0;
    return { x: el.offsetLeft, y: el.offsetTop, from };
  });
}

/* ---------- One frame ---------- */

function progress() {
  const r = story.getBoundingClientRect();
  return clamp(-r.top / (r.height - H));
}

function render(p, time) {
  // Hero copy and spec cards leave first.
  const h = seg(p, 0, .09);
  hero.style.opacity = 1 - h;
  hero.style.setProperty("--hy", `${-h * 50}px`);
  hero.style.visibility = h >= 1 ? "hidden" : "";
  specs.forEach((s, i) => {
    s.style.opacity = 1 - h;
    s.style.transform = `translateX(${h * (60 + i * 40)}px)`;
  });
  cue.style.opacity = 1 - seg(p, 0, .03);
  const wm = seg(p, .02, .18);
  wordmark.style.opacity = (1 - .62 * wm) * (1 - seg(p, .44, .54));
  wordmark.style.scale = 1 + wm * .06;

  // Robot.
  const R = L.robot;
  const m = inOut(seg(p, .02, .15));
  const e = inOut(seg(p, .46, .6));
  const x = lerp(lerp(R.hero.x, R.mid.x, m), R.end.x, e);
  let y = lerp(lerp(R.hero.y, R.mid.y, m), R.end.y, e);
  const rh = lerp(lerp(R.hero.h, R.mid.h, m), R.end.h, e);
  if (!calm) y += Math.sin(time / 700) * 5 * (1 - e * .7);
  robot.style.transform = `translate(${x}px, ${y}px) scale(${rh / R.base})`;
  const pose = seg(p, .48, .54);
  wave.style.opacity = 1 - pose;
  tap.style.opacity = pose;
  moveBaton(p, pose);
  const linked = band(p, .26, .32, .44, .5);
  halo.style.setProperty("--ring", linked);
  chip.style.opacity = band(p, .3, .35, .44, .48);

  // Agents fly in, wire up, then fall into the robot.
  const chest = { x, y: y + rh * .06 };
  agents.forEach((el, i) => {
    const a = L.agents[i];
    const tin = out(seg(p, .04 + i * .028, .17 + i * .028));
    const conv = inOut(seg(p, .44 + i * .012, .53 + i * .012));
    const fx = a.from === 0 ? 0 : a.from * W * .55;
    const fy = a.from === 0 ? -H * .5 : H * .1;
    const float = calm ? 0 : Math.sin(time / 900 + i * 1.7) * 5 * tin * (1 - conv);
    const dx = lerp(fx, 0, tin) + (chest.x - a.x) * conv;
    const dy = lerp(fy, 0, tin) + (chest.y - a.y) * conv + float;
    const s = lerp(.85, 1, tin) * lerp(1, .2, conv);
    el.style.transform = `translate(${dx}px, ${dy}px) rotate(${(1 - tin) * a.from * 10}deg) scale(${s})`;
    el.style.opacity = tin * (1 - conv);

    // Wire from the card to the robot's chest.
    const { path, dots } = lines[i];
    const draw = inOut(seg(p, .22 + i * .02, .34 + i * .02)) * (1 - conv);
    const cx = a.x + dx, cy = a.y + dy;
    const mx = lerp(cx, chest.x, .5);
    path.setAttribute("d", `M${cx} ${cy}C${mx} ${cy} ${mx} ${chest.y} ${chest.x} ${chest.y}`);
    path.style.strokeDashoffset = 1 - draw;
    path.style.opacity = draw > 0 ? 1 : 0;
    const len = draw > .02 ? path.getTotalLength() : 0;
    dots.forEach((d, k) => {
      const f = ((calm ? p * 8 : time / 1600) + i * .29 + k * .5) % 1;
      const on = draw >= .99 ? 1 : 0;
      if (on && len) {
        const pt = path.getPointAtLength(len * f);
        d.setAttribute("cx", pt.x);
        d.setAttribute("cy", pt.y);
      }
      d.style.opacity = on * Math.sin(f * Math.PI) * (1 - conv);
    });
  });

  // The Mac rises, then zooms until its screen is the whole stage.
  const M = L.mac;
  const rise = out(seg(p, .47, .6));
  const zoom = inOut(seg(p, .59, .69));
  const startY = H + M.lh * M.s0 * .5 + 60;
  const cy = lerp(lerp(startY, M.smallY, rise), M.finalY, zoom);
  // At the end it steps back into a laptop, so the section ends on the page, not on a cut.
  const back2 = mobile ? 0 : inOut(seg(p, .92, 1));
  let X = W / 2, Y = cy, S = lerp(M.s0, 1, zoom);
  if (L.cam) {
    // Once the Mac is in, the camera follows the story: phone, chat, wide, chat, phone.
    const cw = inOut(seg(p, .63, .7));
    if (cw > 0) {
      const c = camera(seg(p, .66, .9));
      X = lerp(X, c.x, cw); Y = lerp(Y, c.y, cw); S = lerp(S, c.k, cw);
    }
  }
  X = lerp(X, W / 2, back2); Y = lerp(Y, H * .47, back2); S = lerp(S, M.s1, back2);
  mac.style.transform = `translate(${X - M.lw / 2}px, ${Y - M.lh / 2}px) scale(${S})`;
  mac.style.visibility = p > .45 ? "visible" : "hidden";

  // Captions and chapters.
  const vis = [band(p, .1, .14, .28, .31), band(p, .32, .36, .46, .5), band(p, .6, .63, .78, .81), seg(p, .82, .86) * (1 - seg(p, .92, .95))];
  caps.forEach((c, i) => {
    c.style.opacity = vis[i];
    c.style.transform = `translateY(${(1 - vis[i]) * 16}px)`;
  });
  capsBox.classList.toggle("right", !mobile && p > .58);
  chapters.classList.toggle("on", p > .08 && p < .58);
  const chap = p < .31 ? 0 : p < .55 ? 1 : 2;
  chapLis.forEach((li, i) => li.classList.toggle("on", i === chap));
  // The bar stays away until the full-screen Mac has scrolled off.
  bar.classList.toggle("away", !mobile && p > .6 && p < .95);

  // On the Mac: the baton is picked up, handed to Claude Code, and passed back.
  if (p > .55) act(seg(p, .66, .9));
  if (mobile) {
    const ml = seg(p, .64, .69);
    mobileLog.style.opacity = ml;
    mobileLog.style.transform = `translateY(${(1 - ml) * 20}px)`;
  }
}

// Where the Mac's centre goes, and its scale, for a shot.
function shotOf(s) {
  const M = L.mac;
  return { x: s.s[0] - (s.f[0] - M.lw / 2) * s.k, y: s.s[1] - (s.f[1] - M.lh / 2) * s.k, k: s.k };
}
const CAM = [[0, "phone"], [.15, "phone"], [.25, "chat"], [.36, "chat"], [.42, "wide"], [.6, "wide"], [.67, "chat"], [.8, "chat"], [.87, "phone"], [1, "phone"]];
function camera(q) {
  let i = 0;
  while (i < CAM.length - 2 && q > CAM[i + 1][0]) i++;
  const [qa, a] = CAM[i], [qb, b] = CAM[i + 1];
  const A = shotOf(L.cam[a]), B = shotOf(L.cam[b]);
  const t = inOut(seg(q, qa, qb));
  return { x: lerp(A.x, B.x, t), y: lerp(A.y, B.y, t), k: lerp(A.k, B.k, t) };
}

function deskPoint(el, fx = .5, fy = .5) {
  const d = desk.getBoundingClientRect();
  const r = el.getBoundingClientRect();
  const k = d.width / 1440;
  return [(r.left - d.left + r.width * fx) / k, (r.top - d.top + r.height * fy) / k];
}

// The baton. It shows up in the mascot's empty hand as the tap pose comes in, sized
// to the hand, then leaves it: to the task, into Claude Code, and to Send back,
// shrinking to the desk's scale on the way. Stage pixels throughout.
const HAND = [.935, .7]; // the empty fist in mascot-tap.webp, as shares of the image
const BATON = 30;        // the baton's length in CSS pixels, before scaling
function moveBaton(p, pose) {
  const q = seg(p, .66, .9);
  const s = stage.getBoundingClientRect();
  const d = desk.getBoundingClientRect();
  const k = d.width / 1440;
  const r = tap.getBoundingClientRect();
  const onStage = ([x, y]) => [d.left - s.left + x * k, d.top - s.top + y * k];
  const p0 = [r.left - s.left + r.width * HAND[0], r.top - s.top + r.height * HAND[1]];
  const p1 = onStage(deskPoint(taskMsg));
  const p2 = onStage(deskPoint(field, .85, 1.6));
  const p3 = onStage(deskPoint(btnSend));
  const held = r.height * .3 / BATON;
  const leg = inOut(seg(q, .12, .28));

  let cx, cy;
  if (q < .12) [cx, cy] = p0;
  else if (q < .28) { cx = lerp(p0[0], p1[0], leg); cy = lerp(p0[1], p1[1], leg); }
  else if (q < .36) [cx, cy] = p1;
  else if (q < .62) { const t = inOut(seg(q, .36, .44)); cx = lerp(p1[0], p2[0], t); cy = lerp(p1[1], p2[1], t); }
  else { const t = inOut(seg(q, .62, .72)); cx = lerp(p2[0], p3[0], t); cy = lerp(p2[1], p3[1], t); }
  // On the desk it leans 35° left, band end up, like a pointer. In the fist it stands
  // across the arm, leaning 35° right, gripped low so most of it shows.
  const grip = (1 - leg) * held * BATON * .22;
  cx += grip * Math.sin(Math.PI * 35 / 180);
  cy -= grip * Math.cos(Math.PI * 35 / 180);
  cursor.style.transform = `translate(${cx}px, ${cy}px) rotate(${(1 - leg) * 70 - 35}deg) scale(${lerp(held, k, leg)})`;
  cursor.style.opacity = pose;
}

function act(q) {
  desk.classList.toggle("busy", q > 0 && q < .99);
  desk.classList.toggle("ids", q > .02 && q < .3);

  // Baton's log: [starts, done] for each step.
  const steps = [[0, .12], [.12, .34], [.38, .62], [.62, .78]];
  logs.forEach(items => items.forEach((li, i) => {
    const [a, b] = steps[i];
    li.classList.toggle("run", q > a && q < b);
    li.classList.toggle("done", q >= b);
  }));

  const p1 = deskPoint(taskMsg);
  const p3 = deskPoint(btnSend);

  // Handoffs: picking up the task, and passing the answer back.
  const c1 = seg(q, .28, .36), c2 = seg(q, .72, .8);
  const click = c1 > 0 && c1 < 1 ? [c1, p1] : c2 > 0 && c2 < 1 ? [c2, p3] : null;
  if (click) {
    const [t, [rx, ry]] = click;
    ripple.style.transform = `translate(${rx}px, ${ry}px) scale(${lerp(.3, 1.6, out(t))})`;
    ripple.style.opacity = 1 - t;
  } else ripple.style.opacity = 0;
  taskMsg.classList.toggle("pressed", q > .28 && q < .32);
  btnSend.classList.toggle("pressed", q > .72 && q < .76);

  // Claude Code opens with the task, then the ✅ DONE reply lands in the chat.
  const sh = seg(q, .32, .38) * (1 - seg(q, .76, .8));
  sheet.style.opacity = sh;
  sheet.style.transform = `translateY(${(1 - sh) * -8}px) scale(${lerp(.96, 1, sh)})`;
  sheet.classList.toggle("typing", q > .36 && q < .64);
  typed.textContent = TITLE.slice(0, Math.round(seg(q, .4, .6) * TITLE.length));
  const ev = seg(q, .78, .86);
  doneMsg.style.opacity = ev > 0 ? 1 : 0;
  doneMsg.style.transform = `scale(${lerp(.6, 1, back(ev))})`;
  // The phone: you ask, Instinct answers, it shows progress, then the result.
  const shows = [seg(q, 0, .05), seg(q, .08, .13), seg(q, .4, .45) * (1 - seg(q, .8, .84)), seg(q, .84, .9)];
  phoneMsgs.forEach((m, i) => {
    m.style.opacity = shows[i];
    m.style.transform = `scale(${lerp(.7, 1, back(shows[i]))})`;
    m.style.display = i === 2 && shows[i] === 0 && q > .8 ? "none" : "";
  });
  phone.classList.toggle("sent", q > .03 && q < .3);
}

/* ---------- Loop ---------- */

let running = false;
function frame(time) {
  if (!running) return;
  render(progress(), time);
  requestAnimationFrame(frame);
}

layout();
render(progress(), 0);
{
  new IntersectionObserver(([entry]) => {
    const was = running;
    running = entry.isIntersecting;
    if (running && !was) requestAnimationFrame(frame);
  }, { rootMargin: "200px 0px" }).observe(story);
}
let resizeQueued = false;
addEventListener("resize", () => {
  if (resizeQueued) return;
  resizeQueued = true;
  requestAnimationFrame(() => {
    resizeQueued = false;
    layout();
    render(progress(), performance.now());
  });
});
document.fonts?.ready.then(() => { layout(); render(progress(), performance.now()); });

const solid = () => bar.classList.toggle("solid", scrollY > 8);
addEventListener("scroll", solid, { passive: true });
solid();

/* ---------- Copy button ---------- */

// The hero's "Ask Claude Code" button copies the set-up prompt.
$$("[data-ask]").forEach(button => button.addEventListener("click", async () => {
  const label = button.querySelector(".ask-label");
  const before = label.innerHTML;
  try {
    await navigator.clipboard.writeText($("#ask-claude code").textContent);
    label.textContent = "Copied. Paste it in Claude Code";
  } catch {
    $("#ask-claude").open = true;
    $("#ask-claude").scrollIntoView({ behavior: "smooth", block: "center" });
    return;
  }
  setTimeout(() => (label.innerHTML = before), 2200);
}));

$$("[data-copy]").forEach(button => button.addEventListener("click", async () => {
  const text = button.parentElement.querySelector("code").textContent;
  try {
    await navigator.clipboard.writeText(text);
    button.textContent = "Copied";
  } catch {
    button.textContent = "Select it";
  }
  setTimeout(() => (button.textContent = "Copy"), 1600);
}));

/* ---------- GitHub: stars and releases ---------- */

async function github(path) {
  const key = `baton:${path}`;
  try {
    const hit = JSON.parse(sessionStorage.getItem(key));
    if (hit && Date.now() - hit.t < 10 * 60 * 1000) return hit.v;
  } catch {}
  const response = await fetch(`https://api.github.com/repos/${REPO}${path}`, { headers: { Accept: "application/vnd.github+json" } });
  if (!response.ok) throw new Error(`GitHub ${response.status}`);
  const value = await response.json();
  try { sessionStorage.setItem(key, JSON.stringify({ t: Date.now(), v: value })); } catch {}
  return value;
}

const compact = new Intl.NumberFormat("en", { notation: "compact" });
const day = new Intl.DateTimeFormat("en", { month: "short", day: "numeric", year: "numeric" });
const rel = new Intl.RelativeTimeFormat("en", { numeric: "auto" });

function ago(date) {
  const s = (date - Date.now()) / 1000;
  const units = [["year", 31536000], ["month", 2592000], ["week", 604800], ["day", 86400], ["hour", 3600], ["minute", 60]];
  for (const [unit, size] of units) if (Math.abs(s) >= size) return rel.format(Math.round(s / size), unit);
  return "just now";
}

function size(bytes) {
  return bytes >= 1048576 ? `${(bytes / 1048576).toFixed(1)} MB` : `${Math.round(bytes / 1024)} KB`;
}

function el(tag, cls, text) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text != null) node.textContent = text;
  return node;
}

// A release ships baton-darwin-arm64 and baton-darwin-amd64. install.sh picks
// the right one, so the page links to the release rather than a binary.
function describe(release) {
  const assets = release.assets || [];
  const bin = assets.find(a => a.name === "baton-darwin-arm64") || assets.find(a => a.name.startsWith("baton-darwin-"));
  const commit = release.target_commitish || "";
  return {
    title: release.tag_name || release.name,
    sha: /^[0-9a-f]{7,40}$/.test(commit) ? commit : null,
    date: new Date(release.published_at || release.created_at),
    bin,
    downloads: assets.reduce((n, a) => n + (a.download_count || 0), 0),
    url: release.html_url,
  };
}

(async () => {
  if (!REPO_PUBLIC) return;
  try {
    const repo = await github("");
    const stars = repo.stargazers_count;
    if (Number.isFinite(stars)) $$("[data-stars]").forEach(c => {
      c.lastElementChild.textContent = compact.format(stars);
      c.hidden = false;
    });
  } catch {}
})();

(async () => {
  const list = $("#relList");
  // Until the repo is public there's nothing to list: drop the section and its link.
  if (!REPO_PUBLIC) {
    list.closest("section").remove();
    document.querySelector('.links a[href="#releases"]')?.remove();
    return;
  }
  try {
    const releases = (await github("/releases?per_page=6")).filter(r => !r.draft);
    if (!releases.length) throw new Error("none");
    const latest = describe(releases[0]);
    $$("[data-latest]").forEach(n => (n.textContent = `${latest.title}${latest.bin ? ` · ${size(latest.bin.size)}` : ""}`));
    list.replaceChildren(...releases.slice(0, 5).map((release, i) => {
      const r = describe(release);
      const li = el("li", `rel${i === 0 ? " latest" : ""}`);
      li.append(el("span", "tag", r.title));
      const info = el("span", "info");
      info.append(el("span", null, `${day.format(r.date)} · ${ago(r.date)}`));
      if (r.bin) info.append(el("span", null, size(r.bin.size)));
      info.append(el("span", null, `${r.downloads} download${r.downloads === 1 ? "" : "s"}`));
      if (r.sha) {
        const a = el("a", null, r.sha.slice(0, 7));
        a.href = `https://github.com/${REPO}/commit/${r.sha}`;
        info.append(a);
      }
      li.append(info);
      li.append(i === 0 ? el("span", "badge", "Latest") : el("span"));
      const dl = el("a", "dl");
      dl.href = r.url;
      dl.innerHTML = '<svg aria-hidden="true"><use href="#i-down"/></svg>';
      dl.append("View release");
      li.append(dl);
      return li;
    }));
  } catch {
    const p = el("li", "rel-empty", "Couldn’t reach GitHub just now. ");
    const a = el("a", null, "See the releases page →");
    a.href = `https://github.com/${REPO}/releases`;
    a.style.textDecoration = "underline";
    p.append(a);
    list.replaceChildren(p);
  }
})();
