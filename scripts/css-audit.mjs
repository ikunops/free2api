#!/usr/bin/env node
// css-audit.mjs —— 检查 embed HTML 的 CSS 完整性（三种实际踩过的坑）
//
//   ① 重复选择器且有冲突值（同一属性被定义成两个不同值，后者意外覆盖前者）
//   ② HTML/JS 用到但 CSS 里没有的类（= 裸样式）
//   ③ 从原型搬 CSS 时丢了 @media 外壳（规则被无条件生效 → 布局错乱）
//
// 用法：node scripts/css-audit.mjs [html路径] [--proto=原型路径]
// 退出码：有问题 1，无问题 0。
import { readFileSync } from "node:fs";

const args = process.argv.slice(2);
const flag = (n, d) => { const h = args.find((a) => a.startsWith("--" + n + "=")); return h ? h.slice(n.length + 3) : d; };
const HTML = args.find((a) => !a.startsWith("--")) || "internal/webui/index.html";
const PROTO = flag("proto", "");

const s = readFileSync(HTML, "utf8");
const styleStart = s.indexOf("<style>");
const styleEnd = s.indexOf("</style>");
if (styleStart < 0 || styleEnd < 0) { console.log("没有 <style> 块"); process.exit(0); }
const css = s.slice(styleStart + 7, styleEnd);

// 块级解析：按花括号深度切分，天然支持多行规则体（旧版按行匹配，多行规则全部漏掉，
// 实测漏掉了「同一个深色主题被定义两遍」这种 bug）。
// 输出每条规则的 { sel, body, line }，并区分 global / @media 内。
function parseRules(text) {
  const global = [], media = [];
  const stack = [];          // 每层：{ type:'media'|'rule', sel?, startLine, bodyStart }
  let line = 1;
  let buf = "";              // 当前累积的「选择器」文本
  let bufLine = 1;
  let mediaDepth = 0;        // >0 表示在 @media 内

  const flushSel = () => { const t = buf.trim(); buf = ""; return t; };

  for (let i = 0; i < text.length; i++) {
    const c = text[i];
    if (c === "\n") { line++; continue; }

    // 注释：整段跳过（保留行号推进）
    if (c === "/" && text[i + 1] === "*") {
      i += 2;
      while (i < text.length && !(text[i] === "*" && text[i + 1] === "/")) { if (text[i] === "\n") line++; i++; }
      i++;
      continue;
    }

    if (c === "{") {
      const sel = flushSel();
      if (/^@media/.test(sel)) {
        stack.push({ type: "media", sel });
        mediaDepth++;
      } else if (/^@(keyframes|-webkit-keyframes|supports|font-face)/.test(sel)) {
        // @keyframes 内的 0%/12%/from/to 不是选择器；@supports/@font-face 整块也不该参与
        // 「同一选择器冲突」统计。统一按 skip 层压栈，退出时直接丢弃。
        stack.push({ type: "skip", sel });
      } else {
        stack.push({ type: "rule", sel, startLine: line, bodyStart: i + 1 });
      }
      continue;
    }

    if (c === "}") {
      const top = stack.pop();
      if (top && top.type === "media") { mediaDepth = Math.max(0, mediaDepth - 1); continue; }
      if (top && top.type === "skip") continue;
      if (top && top.type === "rule") {
        const body = text.slice(top.bodyStart, i).replace(/\s+/g, " ").trim();
        // 空选择器（如 @keyframes 里漏网的帧）不参与统计
        if (top.sel) {
          const item = { sel: top.sel, body, line: top.startLine };
          (mediaDepth > 0 ? media : global).push(item);
        }
      }
      continue;
    }

    // 选择器文本只在不处于规则体内时累积
    if (!stack.some((x) => x.type === "rule" || x.type === "skip")) {
      if (buf === "") bufLine = line;
      buf += c;
    }
  }
  return { global, media };
}

const { global: globalRules, media: mediaRules } = parseRules(css);
let problems = 0;

// ① 重复选择器 + 冲突值
// 关键：`html[data-theme="dark"]` 和 `[data-theme="dark"]` 在字面上不同，但命中的是同一批元素。
// 只按字符串比对会漏掉「同一主题/同一组件被定义两遍、后者悄悄覆盖前者」这类 bug（实测踩过）。
// 归一化：去掉前导 html / body / :root，只留下真正决定命中的部分。
const normSel = (sel) => sel
  .split(",").map((x) => x.trim()
    .replace(/^html(?=[.\[]|$)/, "")
    .replace(/^body(?=[.\[]|$)/, "")
    .replace(/^:root$/, ""))
  .filter(Boolean).sort().join(",");

const bySel = new Map();
for (const r of globalRules) {
  const k = normSel(r.sel) || r.sel;
  if (!bySel.has(k)) bySel.set(k, []);
  bySel.get(k).push(r);
}
const conflicts = [];
for (const [sel, list] of bySel) {
  if (list.length < 2) continue;
  const props = new Map();
  for (const r of list) {
    for (const kv of r.body.split(";")) {
      const idx = kv.indexOf(":");
      if (idx < 0) continue;
      const k = kv.slice(0, idx).trim(), v = kv.slice(idx + 1).trim();
      if (!props.has(k)) props.set(k, []);
      props.get(k).push({ v, line: r.line });
    }
  }
  for (const [k, vs] of props) {
    const uniq = [...new Set(vs.map((x) => x.v))];
    if (uniq.length > 1) conflicts.push({ sel, prop: k, vals: uniq, lines: vs.map((x) => x.line) });
  }
}
console.log("=== ① 全局重复选择器且有冲突值 ===");
if (!conflicts.length) console.log("（无）");
else {
  conflicts.forEach((c) => console.log("  " + c.sel + "  " + c.prop + ": " + c.vals.join(" vs ") + "  (行 " + c.lines.join(",") + ")"));
  problems += conflicts.length;
}

// ② 用到但无样式的类
const used = new Set();
for (const m of s.matchAll(/class="([^"]+)"/g)) {
  m[1].split(/\s+/).forEach((c) => { if (c && !/[+'$]/.test(c)) used.add(c); });
}
const selAll = globalRules.concat(mediaRules).map((r) => r.sel).join(" ");
const undef = [...used].filter((c) => {
  const re = new RegExp("\\." + c.replace(/[.*+?^${}()|[\]\\]/g, "\\$&") + "(?![\\w-])");
  return !re.test(selAll);
});
const KEY = /^(dlg-[\w-]+|steps?|sdot|ring|wt|errbox|warnbox|donebox|bigcheck|rlist|wait|linkbtn|manual|hintp|rcard|fgrp|who|pill|uidline|sub2|cbtn|numv|icbtn|ghost|mcell|bad|acts|page-head|rcards|lgsteps|dangerb)$/;
const keyMissing = undef.filter((c) => KEY.test(c));
console.log("\n=== ② 关键类用到但无样式 ===");
if (!keyMissing.length) console.log("（无）");
else {
  keyMissing.forEach((c) => console.log("  ✗ " + c));
  problems += keyMissing.length;
}

// ③ @media 被压平
if (PROTO) {
  const p = readFileSync(PROTO, "utf8");
  const pCss = p.slice(p.indexOf("<style"), p.indexOf("</style>"));
  const proto = parseRules(pCss);
  const protoMediaSels = new Set(proto.media.map((r) => r.sel));
  const protoGlobalSels = new Set(proto.global.map((r) => r.sel));
  const prodMediaSels = new Set(mediaRules.map((r) => r.sel));

  // 只有「原型没有全局版」时，生产出现全局版才算被压平
  const flat = [];
  for (const sel of protoMediaSels) {
    if (protoGlobalSels.has(sel)) continue;
    const g = globalRules.find((r) => r.sel === sel);
    if (g && !prodMediaSels.has(sel)) flat.push({ sel, line: g.line });
  }
  console.log("\n=== ③ 原型只在 @media 内、生产却是全局（丢失外壳）===");
  if (!flat.length) console.log("（无）");
  else {
    flat.forEach((x) => console.log("  ⚠ " + x.sel + "  (行 " + x.line + ")"));
    problems += flat.length;
  }
}

console.log("\n=== 汇总 === 问题数 " + problems + (problems ? " → CSS 不完整" : " → CSS 完整"));
process.exitCode = problems > 0 ? 1 : 0;
