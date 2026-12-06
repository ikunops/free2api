#!/usr/bin/env node
// geo-diff.mjs —— 原型 vs 生产：同一交互阶段逐项几何比对
//
// 解决的问题：靠目测修 UI 会反复漏。本脚本把两边都驱动到同一状态，量同一批元素的
// 左边界/宽度/高度 + 关键 computed style，逐项列出差值，非 0 即失败。
//
// 用法：
//   node scripts/geo-diff.mjs --proto=<原型file://或http> --prod=<生产URL> --stage=login2
//
// stage:
//   login2   登录弹窗第 2 步（步骤条 + 等待面板 + 按钮组）  ← 默认
//   login1   登录弹窗第 1 步（版本选择 + 备注）
//
// 退出码：有差异 1，全 0 或 0。
import { spawn } from "node:child_process";
import { rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { resolve } from "node:path";

const args = process.argv.slice(2);
const flag = (n, d) => { const h = args.find((a) => a.startsWith("--" + n + "=")); return h ? h.slice(n.length + 3) : d; };
const PROTO = flag("proto", "");
const PROD = flag("prod", "http://127.0.0.1:18085/");
const STAGE = flag("stage", "login2");
const THEME = flag("theme", "");   // light / dark / 空=不干预（跟随系统）
const CHROME = flag("chrome", "C:/Program Files/Google/Chrome/Application/chrome.exe");
const TOL = Number(flag("tol", "0"));

if (!PROTO) { console.error("必须给 --proto=<原型路径>"); process.exit(2); }

const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

async function openPage(url) {
  const port = 10300 + Math.floor(Math.random() * 200);
  const prof = resolve(tmpdir(), "geo-" + process.pid + "-" + Math.floor(Math.random() * 9999));
  const ch = spawn(CHROME, ["--headless=new", "--disable-gpu", `--remote-debugging-port=${port}`,
    `--user-data-dir=${prof}`, "--window-size=1280,900", "about:blank"], { stdio: "ignore" });
  let t = null;
  for (let i = 0; i < 60 && !t; i++) {
    await sleep(200);
    try { const l = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json(); t = l.find((x) => x.type === "page"); } catch {}
  }
  if (!t) { ch.kill(); throw new Error("无法连接 Chrome（端口 " + port + "）"); }
  const ws = new WebSocket(t.webSocketDebuggerUrl);
  await new Promise((r) => (ws.onopen = r));
  let id = 0; const pend = new Map();
  ws.onmessage = (m) => { const d = JSON.parse(m.data); if (d.id && pend.has(d.id)) { const p = pend.get(d.id); pend.delete(d.id); p(d.result); } };
  const send = (m, p = {}) => new Promise((r) => { const i = ++id; pend.set(i, r); ws.send(JSON.stringify({ id: i, method: m, params: p })); });
  const js = async (e) => {
    const r = await send("Runtime.evaluate", { expression: e, awaitPromise: true, returnByValue: true });
    if (r.exceptionDetails) return "EXC: " + (r.exceptionDetails.exception?.description || r.exceptionDetails.text);
    return r.result?.value;
  };
  await send("Page.enable"); await send("Runtime.enable");
  await send("Emulation.setDeviceMetricsOverride", { width: 1280, height: 900, deviceScaleFactor: 2, mobile: false });
  await send("Page.navigate", { url }); await sleep(3200);
  const close = () => { try { ws.close(); } catch {} ch.kill(); try { rmSync(prof, { recursive: true, force: true }); } catch {} };
  return { js, send, close };
}

// 让页面走进入 login2（第 2 步）
// 生产页要先切到「账号池」才有 [data-add]；原型是静态页不用切，go() 不存在时跳过
const PREP = "(function(){ if(typeof go==='function') go('pool'); return 1 })()";

// 设主题：两边都用同一套机制（html[data-theme]），这样比的就是真实渲染
const setTheme = (t) => t
  ? ["(function(){ document.documentElement.setAttribute('data-theme','" + t + "'); try{localStorage.setItem('f2a_theme','" + t + "')}catch(e){} return 1 })()"]
  : [];

const DRIVE = {
  login1: [
    ...setTheme(THEME),
    PREP,
    1200,
    "(function(){var b=document.querySelector('[data-add]');if(b)b.click();return 1})()",
  ],
  login2: [
    ...setTheme(THEME),
    PREP,
    1200,
    "(function(){var b=document.querySelector('[data-add]');if(b)b.click();return 1})()",
    800,
    "(function(){var b=document.querySelector('dialog[open] button[type=submit], #dlgLogin button[type=submit]');if(b){b.click();return 1}return 0})()",
    4000,
  ],
};

// 每个阶段只量该阶段真实存在的元素（login1 没有步骤条/等待面板，不该纳入比对）
const STAGE_KEYS = {
  login1: ["title", "sub", "rcard1", "rcard2", "rcardB", "rcardSmall", "noteInput", "noteLabel", "foot", "btnCancel"],
  login2: ["title", "sub", "steps", "step1", "dot", "stepB", "stepSmall",
           "wait", "ring", "wtB", "btnOpen", "btnCopy", "manual", "foot", "btnCancel"],
};

const MEASURE = `(function(){
  function M(sel){
    var e=document.querySelector(sel); if(!e) return null;
    var r=e.getBoundingClientRect();
    var cs=getComputedStyle(e);
    return { l:Math.round(r.left), w:Math.round(r.width), h:Math.round(r.height),
             pad:cs.paddingLeft+'/'+cs.paddingRight, fw:cs.fontWeight, ls:cs.letterSpacing, lh:cs.lineHeight,
             border:cs.borderTopWidth+' '+cs.borderTopColor, radius:cs.borderTopLeftRadius };
  }
  var d=document.querySelector('dialog[open]');
  if(!d) return JSON.stringify({__err:'没有打开的 dialog'});
  return JSON.stringify({
    title: M('#dlgTitle'), sub: M('#dlgSub'),
    steps: M('ol'), step1: M('ol li'), dot: M('li .sdot'), stepB: M('ol li b'), stepSmall: M('ol li small'),
    wait: M('.wait'), ring: M('.ring'), wtB: M('.wait b'),
    btnOpen: M('#btnOpen'), btnCopy: M('#btnCopyLink'), manual: M('.manual'),
    foot: M('#dlgFoot'), btnCancel: M('#dlgFoot button'),
    // 第 1 步：版本选择卡片 + 备注输入框
    rcard1: M('.rcard'), rcard2: M('.rcard:nth-of-type(2), .rcard + .rcard'),
    rcardB: M('.rcard b'), rcardSmall: M('.rcard span span, .rcard small'),
    noteLabel: M('label[for=noteInput]'), noteInput: M('#noteInput'),
    __ol: (function(){var o=d.querySelector('ol');if(!o)return null;var c=getComputedStyle(o);
      return {display:c.display,padLeft:c.paddingLeft,marginBottom:c.marginBottom,listStyle:c.listStyleType}})(),
    __li: (function(){var i=d.querySelector('ol li');if(!i)return null;var c=getComputedStyle(i);
      return {display:c.display,padBottom:c.paddingBottom}})(),
    __btn: (function(){var b=document.getElementById('btnOpen');return b?{cls:b.className,display:getComputedStyle(b).display}:null})()
  });
})()`;

async function measure(url) {
  const p = await openPage(url);
  try {
    for (const step of DRIVE[STAGE]) {
      if (typeof step === "number") await sleep(step);
      else await p.js(step);
    }
    // 等 dialog 真的打开（点击后 DOM 需要一帧），最多 4 秒；不要靠固定 sleep 赌
    for (let i = 0; i < 20; i++) {
      const open = await p.js("(function(){ return !!document.querySelector('dialog[open]'); })()");
      if (open === true) break;
      if (i === 19) throw new Error("等不到 dialog[open]（stage=" + STAGE + ", url=" + url + "）");
      await sleep(200);
    }
    await sleep(300);
    const raw = await p.js(MEASURE);
    if (typeof raw !== "string") {
      throw new Error("测量脚本没返回字符串（拿到 " + (raw === undefined ? "undefined" : typeof raw) + "）：" + String(raw).slice(0, 200));
    }
    let parsed;
    try { parsed = JSON.parse(raw); }
    catch (e) { throw new Error("测量结果不是合法 JSON：" + raw.slice(0, 200)); }
    return parsed;
  } finally {
    p.close();
  }
}

let proto, prod;
try {
  proto = await measure(PROTO);
} catch (e) {
  console.error("原型测量失败：" + e.message);
  console.error("  原型地址: " + PROTO);
  console.error("  阶段: " + STAGE + (THEME ? "  主题: " + THEME : ""));
  process.exit(2);
}
try {
  prod = await measure(PROD);
} catch (e) {
  console.error("生产测量失败：" + e.message);
  console.error("  生产地址: " + PROD + "（服务起来了吗？）");
  console.error("  阶段: " + STAGE + (THEME ? "  主题: " + THEME : ""));
  process.exit(2);
}
if (proto.__err || prod.__err) {
  console.error("原型: " + (proto.__err || "ok") + "  生产: " + (prod.__err || "ok"));
  process.exit(2);
}

let bad = 0;
const KEYS = STAGE_KEYS[STAGE] || Object.keys(prod).filter((k) => !k.startsWith("__"));
console.log("═══ 几何比对（原型 vs 生产，容差 " + TOL + "px，阶段 " + STAGE + (THEME ? " / " + THEME : "") + "）═══\n");
console.log("元素".padEnd(12) + "左差".padStart(6) + "宽差".padStart(6) + "高差".padStart(6) + "  ");
for (const k of KEYS) {
  const a = proto[k], b = prod[k];
  if (!a || !b) { console.log(k.padEnd(12) + "  缺失（原型 " + (a ? "有" : "无") + " / 生产 " + (b ? "有" : "无") + "）"); bad++; continue; }
  const dl = b.l - a.l, dw = b.w - a.w, dh = b.h - a.h;
  const ok = Math.abs(dl) <= TOL && Math.abs(dw) <= TOL;
  if (!ok) bad++;
  console.log(k.padEnd(12) + String(dl).padStart(6) + String(dw).padStart(6) + String(dh).padStart(6) + "  " + (ok ? "✓" : "✗"));
}

// 只在该阶段有意义的 computed style 才比
const STYLE_KEYS = STAGE === "login2" ? ["__ol", "__li", "__btn"] : ["__ol"];
console.log("\n═══ 关键 computed style ═══");
for (const k of STYLE_KEYS) {
  const a = JSON.stringify(proto[k]), b = JSON.stringify(prod[k]);
  const ok = a === b;
  if (!ok) bad++;
  console.log("  " + k.replace("__", "").padEnd(12) + (ok ? "✓ " + b : "✗ 原型 " + a + "\n                生产 " + b));
}

// 按钮/输入框排版细项（只比该阶段存在的元素）
const detail = STAGE === "login2"
  ? ["btnOpen", "btnCopy", "btnCancel", "stepB"]
  : ["btnCancel", "noteInput", "rcard1"];
console.log("\n═══ 按钮/控件排版细项 ═══");
for (const k of detail) {
  const a = proto[k], b = prod[k];
  if (!a || !b) continue;
  const same = a.pad === b.pad && a.fw === b.fw && a.ls === b.ls && a.lh === b.lh 
    && (a.border === undefined || a.border === b.border);
  if (!same) bad++;
  console.log("  " + k.padEnd(10) + (same ? "✓ padding/weight/letter-spacing/line-height/边框 全同"
    : "✗ 原型 pad=" + a.pad + " fw=" + a.fw + " ls=" + a.ls + " lh=" + a.lh + " border=" + a.border +
      "\n             生产 pad=" + b.pad + " fw=" + b.fw + " ls=" + b.ls + " lh=" + b.lh + " border=" + b.border));
}

console.log("\n═══ 汇总 === 差异 " + bad + (bad ? " → 未对齐" : " → 与原型一致"));
process.exitCode = bad > 0 ? 1 : 0;
