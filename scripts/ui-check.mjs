#!/usr/bin/env node
/**
 * ui-check.mjs —— 管理页（embed HTML）运行时验收
 *
 * 为什么存在：`go build` 只校验 Go，不校验内嵌的 JS/HTML。改完 internal/webui/index.html
 * 后「编译通过」不代表页面能用。本脚本用无头 Chrome 打开真实页面，做四层断言。
 *
 * 用法：
 *   node scripts/ui-check.mjs                        # 默认 http://127.0.0.1:18081/
 *   node scripts/ui-check.mjs http://127.0.0.1:11041/
 *   node scripts/ui-check.mjs --tab pool --shot=out.png      # 开关一律写成 --名字=值
 *
 * 退出码：0 全过；1 有 FAIL。
 *
 * 依赖：Chrome（默认 Windows 安装路径，可用 CHROME_PATH 覆盖）。无需 playwright。
 */
import { spawn } from "node:child_process";
import { existsSync, mkdirSync, rmSync, writeFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { tmpdir } from "node:os";

const CHROME = process.env.CHROME_PATH || "C:/Program Files/Google/Chrome/Application/chrome.exe";
const argv = process.argv.slice(2);
const opt = (name, dflt) => { const hit = argv.find((a) => a.startsWith("--" + name + "=")); return hit ? hit.slice(name.length + 3) : dflt; };
const TARGET = argv.find((a) => !a.startsWith("--")) || "http://127.0.0.1:18081/";
const TAB = opt("tab", "pool");
const SHOT = opt("shot", "");
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

if (!existsSync(CHROME)) {
  console.error("找不到 Chrome：" + CHROME + "\n可用环境变量 CHROME_PATH 指定。");
  process.exit(1);
}

const port = 9500 + Math.floor(Math.random() * 90);
const profile = resolve(tmpdir(), "ui-check-" + process.pid);
const chrome = spawn(CHROME, ["--headless=new", "--disable-gpu", "--no-first-run", "--disable-extensions",
  "--hide-scrollbars", "--allow-file-access-from-files",
  `--remote-debugging-port=${port}`, `--user-data-dir=${profile}`, "--window-size=1440,980", "about:blank"], { stdio: "ignore" });

let ws, seq = 0;
const pending = new Map(), errors = [];
const send = (method, params = {}) => new Promise((res, rej) => { const id = ++seq; pending.set(id, { res, rej }); ws.send(JSON.stringify({ id, method, params })); });
const js = async (expr) => {
  const r = await send("Runtime.evaluate", { expression: expr, awaitPromise: true, returnByValue: true });
  if (r.exceptionDetails) return { __exc: r.exceptionDetails.exception?.description || r.exceptionDetails.text };
  return r.result?.value;
};

const results = [];
const check = (name, ok, detail) => { results.push({ name, ok: !!ok, detail: String(detail ?? "") }); };

try {
  let target = null;
  for (let i = 0; i < 60 && !target; i++) { await sleep(250); try { const l = await (await fetch(`http://127.0.0.1:${port}/json/list`)).json(); target = l.find((t) => t.type === "page"); } catch { /* 还没起来 */ } }
  if (!target) throw new Error("连不上无头 Chrome");
  ws = new WebSocket(target.webSocketDebuggerUrl);
  await new Promise((res, rej) => { ws.onopen = res; ws.onerror = () => rej(new Error("CDP 连接失败")); });
  ws.onmessage = (m) => {
    const d = JSON.parse(m.data);
    if (d.id && pending.has(d.id)) { const p = pending.get(d.id); pending.delete(d.id); d.error ? p.rej(new Error(d.error.message)) : p.res(d.result); }
    else if (d.method === "Runtime.exceptionThrown") errors.push(d.params.exceptionDetails?.exception?.description || d.params.exceptionDetails?.text);
  };
  await send("Page.enable"); await send("Runtime.enable");
  await send("Emulation.setDeviceMetricsOverride", { width: 1440, height: 980, deviceScaleFactor: 1, mobile: false });
  await send("Page.navigate", { url: TARGET });
  await sleep(3200);

  // 等首屏稳定
  await js("new Promise(function(r){ requestAnimationFrame(function(){ requestAnimationFrame(r); }); })");

  check("页面可访问", true, TARGET);

  // ── 源码层：无 emoji 图标 ──
  const emoji = await js("(function(){ var m = document.body.innerText.match(/[\\u{1F300}-\\u{1FAFF}\\u{2600}-\\u{27BF}]/gu); return m ? m.slice(0,5) : []; })()");
  check("页面无 emoji 图标", Array.isArray(emoji) && emoji.length === 0, Array.isArray(emoji) && emoji.length ? emoji.join(" ") : "无");

  // 切到目标标签页
  const went = await js(`(function(){
    var b = [...document.querySelectorAll('[data-goto]')].find(function(x){ return x.getAttribute('data-goto') === ${JSON.stringify(TAB)}; });
    if (!b) return false; b.click(); return true;
  })()`);
  await sleep(1600);
  check(`切换到 ${TAB} 标签`, went === true, went === true ? "已切换" : "找不到该标签的入口");

  // ── 渲染层：容器溢出 ──
  const ov = await js("(function(){ var w = document.querySelector('.tablewrap'); return w ? { sw: w.scrollWidth, cw: w.clientWidth } : null; })()");
  if (ov) check("表格容器无横向溢出", ov.sw <= ov.cw + 1, `scrollWidth ${ov.sw} ≤ clientWidth ${ov.cw}`);
  else check("表格容器存在", false, "没找到 .tablewrap（该页可能无表格）");

  // ── 交互层：按钮命中区 ──
  const btns = await js(`(function(){
    var list = [...document.querySelectorAll('#view button')];
    var small = list.filter(function(b){ var r = b.getBoundingClientRect(); return r.width > 0 && (r.width < 20 || r.height < 20); });
    return { total: list.length, small: small.map(function(b){ var r=b.getBoundingClientRect(); return (b.textContent.trim().slice(0,10)||'(图标)') + ' ' + Math.round(r.width) + 'x' + Math.round(r.height); }) };
  })()`);
  check("按钮命中区 ≥20px", btns && btns.small.length === 0, btns ? `${btns.total} 个按钮，过小 ${btns.small.length} 个 ${btns.small.slice(0,3).join(", ")}` : "量取失败");

  // ── 交互层：点击有响应（用页面上第一个带 data-action 的按钮）──
  const clickTest = await js(`(function(){
    var b = document.querySelector('#view [data-action]');
    if (!b) return { skip: true };
    var before = document.getElementById('view').innerHTML.length;
    b.click();
    return { action: b.getAttribute('data-action'), before: before };
  })()`);
  await sleep(900);
  if (clickTest && clickTest.skip) check("点击有响应", true, "该页无 data-action 按钮，跳过");
  else {
    const after = await js("(function(){ return { len: document.getElementById('view').innerHTML.length, menu: !!(document.getElementById('menu') && !document.getElementById('menu').hidden) }; })()");
    check("点击有响应", after && (after.len !== clickTest.before || after.menu), `action=${clickTest && clickTest.action}，视图长度 ${clickTest && clickTest.before} → ${after && after.len}${after && after.menu ? "，菜单已展开" : ""}`);
  }

  // ── 弹窗关闭：data-close（取消 / × / 关闭）必须真的能关掉 ──
  const canClose = await js("(function(){ var b=document.querySelector('#dlgLogin [data-close]'); return b ? true : false; })()");
  if (canClose) {
    await js("document.getElementById('dlgLogin').showModal()");
    await sleep(300);
    await js("(function(){ var b=document.querySelector('#dlgLogin [data-close]'); if(b) b.click(); })()");
    await sleep(500);
    const closed = await js("document.getElementById('dlgLogin').open");
    check('取消/关闭能关弹窗', closed === false, closed === false ? '已关闭' : '点了没关（检查选择器是否含 [data-close]）');
  } else {
    check('取消/关闭能关弹窗', true, '无 data-close，跳过');
  }

  // ── 菜单里的「刷新凭证」必须真的返回 200（不能是前端有按钮、后端没路由）──
  const refRes = await js(`(async function(){
    var uid = (S.status && S.status.accounts && S.status.accounts[0]) ? S.status.accounts[0].uid : '';
    if (!uid) return { skip: true };
    try{
      var r = await fetch('/admin/accounts/' + encodeURIComponent(uid) + '/refresh', { method:'POST', headers:{'Content-Type':'application/json'}, body:'{}' });
      var j = await r.json().catch(function(){ return null; });
      return { status: r.status, err: j && j.error && j.error.code, msg: j && j.error && j.error.message };
    }catch(e){ return { error: e.message }; }
  })()`);
  if (refRes && refRes.skip) {
    check('刷新凭证端点可用', true, '无账号，跳过');
  } else if (refRes && refRes.status === 200) {
    check('刷新凭证端点可用', true, 'HTTP 200（真的换了 token）');
  } else if (refRes && refRes.err === 'no_refresh_token') {
    check('刷新凭证端点可用', true, 'HTTP ' + refRes.status + ' 但端口存在（该号是长期密钥，正常拒绝）');
  } else if (refRes && refRes.err === 'refresh_blocked') {
    check('刷新凭证端点可用', true, 'HTTP ' + refRes.status + ' 但端口存在（该号登录态归 wb-switch，网关按设计拒绝抢刷）');
  } else {
    check('刷新凭证端点可用', false, 'HTTP ' + (refRes && refRes.status) + ' ' + ((refRes && (refRes.err || refRes.msg || refRes.error)) || '') + ' ← 检查后端有没有注册该路由');
  }

  // ── 行内动作：积分按钮必须能打开余额明细（data-action 有分支才算接线）──
  const creditBtn = await js("document.querySelector('#view [data-action=\"pool-credits\"]') ? true : false");
  if (creditBtn) {
    await js("document.querySelector('#view [data-action=\"pool-credits\"]').click()");
    await sleep(900);
    const cr = await js("(function(){ var d=document.getElementById('dlgCredits'); return { open: d?d.open:false, w: d?Math.round(d.getBoundingClientRect().width):0 }; })()");
    check('积分按钮可打开明细', cr && cr.open === true, cr && cr.open ? ('已开，宽 ' + cr.w + 'px') : '点了没打开（检查 actOn 有没有 pool-credits 分支）');
    if (cr && cr.open) {
      // 弹窗必须有宽度（没样式的 dialog 会塌）
      check('余额弹窗有样式', cr.w >= 300, '宽 ' + cr.w + 'px' + (cr.w >= 300 ? '' : ' ← 可能缺 dialog CSS'));
      await js("document.getElementById('dlgCredits').close()");
      await sleep(300);
    }
  } else {
    check('积分按钮可打开明细', true, '该页无 pool-credits，跳过');
  }

  // ── 弹窗样式：dialog 必须有背景/圆角（否则是裸的）──
  const dlgStyle = await js("(function(){ var d=document.getElementById('dlgLogin'); if(!d) return null; var cs=getComputedStyle(d); return { bg: cs.backgroundColor, radius: cs.borderTopLeftRadius, shadow: cs.boxShadow.slice(0,20) }; })()");
  if (dlgStyle) {
    const hasBg = dlgStyle.bg && dlgStyle.bg !== 'rgba(0, 0, 0, 0)' && dlgStyle.bg !== 'transparent';
    check('弹窗有基础样式', hasBg && dlgStyle.radius !== '0px', 'bg=' + dlgStyle.bg + ' radius=' + dlgStyle.radius);
  } else {
    check('弹窗有基础样式', true, '无 dialog，跳过');
  }

  // ── 导航：每个顶层页面都必须能点进去并渲染出内容 ──
  // 注意：sources 页会探查本机来源（注册表/进程/目录），首次要 1~5 秒才从
  // 「正在读取本机可用的来源…」（len=87）变成真实内容。等固定 900ms 会误报 FAIL。
  // 所以这里改成轮询等视图「不再是加载占位」或超时。
  const navIds = await js("[...document.querySelectorAll('#nav [data-goto]')].map(function(x){ return x.getAttribute('data-goto'); })");
  if (Array.isArray(navIds) && navIds.length) {
    const failed = [];
    for (const id of navIds) {
      await js("var b=document.querySelector('#nav [data-goto=\"" + id + "\"]'); if(b) b.click();");
      // 轮询：视图渲染出真实内容（>200 字符且无加载占位文案），最多 8 秒
      let r = null, ok = false;
      for (let i = 0; i < 40; i++) {
        await sleep(200);
        r = await js("(function(){ var v=document.getElementById('view'); return { tab:S.tab, len: v.innerHTML.length, loading: /正在读取/.test(v.innerText) }; })()");
        if (r && r.tab === id && r.len >= 200 && !r.loading) { ok = true; break; }
      }
      if (!ok) failed.push(id + '(tab=' + (r && r.tab) + ',len=' + (r && r.len) + (r && r.loading ? ',仍在加载' : '') + ')');
    }
    check('全部导航页可打开', failed.length === 0, failed.length ? failed.join(' ') : navIds.length + ' 页全部正常');
    // 回到 pool 继续后面的检查
    await js("var b=document.querySelector('#nav [data-goto=\"pool\"]'); if(b) b.click();");
    await sleep(900);
  } else {
    check('全部导航页可打开', true, '未找到导航，跳过');
  }

  // ── 添加账号：按钮存在且能打开登录弹窗 ──
  const hasAdd = await js("document.querySelector('[data-add]') ? true : false");
  if (hasAdd) {
    await js("document.querySelector('[data-add]').click()");
    await sleep(900);
    const loginOpen = await js("(function(){ var d=document.getElementById('dlgLogin'); return d ? d.open : false; })()");
    check('添加账号可打开', loginOpen === true, loginOpen === true ? '登录弹窗已开' : '点了没打开');
    // ── 图标完整性：页面里不允许出现 d="undefined" 的 path（ICON 表缺 key 的典型症状）──
    // 踩过：ICON.external 被合并丢了，svg("external") 算出 undefined → 图标不渲染但盒子占位
    // → 「按钮宽度和文字长度对不上」。这里全页扫一遍。
    const badIcons = await js(`(function(){
      var out = [];
      document.querySelectorAll('svg path').forEach(function(p){
        var d = p.getAttribute('d');
        if (d === 'undefined' || d === 'null' || !d) {
          var host = p.closest('button,[data-add],[data-action]') || p.parentElement;
          out.push((host && (host.id || host.textContent.trim().slice(0, 12))) || '未知');
        }
      });
      return out;
    })()`);
    check('图标路径无 undefined', Array.isArray(badIcons) && badIcons.length === 0,
      Array.isArray(badIcons) && badIcons.length ? '损坏图标: ' + badIcons.slice(0, 4).join(' | ') : '全部有效');
    await js("(function(){ var d=document.getElementById('dlgLogin'); if(d && d.open) d.close(); })()");
    await sleep(300);
  } else {
    check('添加账号可打开', true, '该页无 data-add，跳过');
  }

  // ── 交互层：⋯ 行内菜单（data-menu）必须真的能打开 ──
  const hasDots = await js("document.querySelector('#view [data-menu]') ? true : false");
  if (hasDots) {
    await js("document.querySelector('#view [data-menu]').click()");
    await sleep(700);
    const menuState = await js("(function(){ var m = document.getElementById('menu'); if (!m) return { ok:false, n:0, why:'无 #menu' }; var n = m.querySelectorAll('button[data-mi]').length; return { ok: !m.hidden && n > 0, n: n }; })()");
    check('⋯ 菜单可打开', menuState && menuState.ok, menuState ? ('visible=' + menuState.ok + ' 项数=' + menuState.n) : '量取失败');
    check('菜单项不少于 4 个', menuState && menuState.n >= 4, (menuState ? menuState.n : 0) + ' 项' + (menuState && menuState.n < 4 ? ' ← 检查 poolCaps 前置条件' : ''));
    const miCount = await js("(function(){ var b = document.querySelector('#menu button[data-mi]'); if (!b) return 0; b.click(); return 1; })()");
    await sleep(500);
    check('菜单项可点击', miCount === 1, miCount === 1 ? '已点第一项' : '菜单里没有可点的项');
  } else {
    check('⋯ 菜单可打开', true, '该页无 data-menu，跳过');
  }

  // ── 弹窗对账：枚举页面上所有 dialog，能开的都开一遍 ──
  const dialogs = await js("(function(){ return [...document.querySelectorAll('dialog')].map(function(d){ return d.id; }); })()");
  check("弹窗已挂载", Array.isArray(dialogs) && dialogs.length > 0, Array.isArray(dialogs) ? dialogs.length + " 个: " + dialogs.join(",") : "0 个");
  if (Array.isArray(dialogs) && dialogs.length) {
    for (const id of dialogs) {
      const r = await js(`(function(){
        var d = document.getElementById(${JSON.stringify(id)});
        if (!d) return { err: 'no el' };
        try { d.showModal(); } catch (e) { return { err: e.message }; }
        var body = d.querySelector('.dlg-body, .mbody, div:not(:first-child)');
        var ov = body ? body.scrollHeight > body.clientHeight + 1 : null;
        d.close();
        return { opened: true, overflow: ov };
      })()`);
      check(`弹窗 ${id} 可打开`, r && r.opened === true, r && r.err ? r.err : "ok");
    }
  }

  // ── hidden 元素必须真的不可见 ──
  // HTML 的 hidden 属性只是 UA 默认 display:none（特异性 0,0,1），任何类选择器
  // （如 .who{display:flex}）都能盖掉它 → 该藏的元素照样占位显示成空白块。
  const hiddenBad = await js(`(function(){
    var out = [];
    var all = document.querySelectorAll('[hidden]');
    for (var i = 0; i < all.length; i++) {
      var el = all[i];
      var cs = getComputedStyle(el);
      if (cs.display !== 'none') {
        out.push((el.id || el.className || el.tagName) + ' → display:' + cs.display);
      }
    }
    return out;
  })()`);
  check("hidden 元素真的隐藏",
    Array.isArray(hiddenBad) && hiddenBad.length === 0,
    Array.isArray(hiddenBad) && hiddenBad.length ? hiddenBad.slice(0, 4).join(" | ") : "全部 display:none");

  // ── 表单控件边框必须可见 ──
  // 踩过：输入框没带 class="field"，退回 input{border:1px solid var(--line)}，
  // 而 --line 在浅色下是 #ececea → 白底白框，只剩浏览器 appearance:auto 画的原生
  // 内嵌线可见，于是同一个输入框看着像「两个框」。这里按亮度差判定边框是否真的能看见。
  for (const theme of ["light", "dark"]) {
    await js(`(function(){ document.documentElement.setAttribute('data-theme', ${JSON.stringify(theme)}); return 1 })()`);
    await sleep(120);
    const invisible = await js(`(function(){
      function lum(c){ var m = String(c).match(/\\d+/g); if(!m) return 0; return 0.299*+m[0] + 0.587*+m[1] + 0.114*+m[2]; }
      var out = [], els = document.querySelectorAll('input,select,textarea');
      for (var i = 0; i < els.length; i++) {
        var e = els[i], t = e.getAttribute('type') || '';
        if (t === 'checkbox' || t === 'radio' || t === 'hidden') continue;
        var r = e.getBoundingClientRect();
        if (r.width < 10 || r.height < 8) continue;
        var cs = getComputedStyle(e);
        if (cs.display === 'none' || cs.visibility === 'hidden') continue;
        if (Math.abs(lum(cs.borderTopColor) - lum(cs.backgroundColor)) < 12) {
          out.push((e.id || e.className || e.tagName) + ' border=' + cs.borderTopColor + ' bg=' + cs.backgroundColor);
        }
      }
      return out;
    })()`);
    check(`表单控件边框可见（${theme}）`,
      Array.isArray(invisible) && invisible.length === 0,
      Array.isArray(invisible) && invisible.length ? invisible.slice(0, 3).join(" | ") : "全部可见");
  }
  await js("(function(){ document.documentElement.setAttribute('data-theme','light'); return 1 })()");

  // ── 聚焦态只允许一种框（边框+光圈一体，不许再画 outline）──
  // 踩过：input:focus 画 box-shadow 光圈，input:focus-visible 又画 outline，
  // 鼠标点击聚焦时两条同时命中 → 光圈外面套一圈描边 = 用户看到的「点击后两个框」。
  // 注意：必须用 CDP Input.dispatchMouseEvent 真点。.focus() 不产生 :focus-visible 语义，
  // 模拟不出用户实际看到的状态。
  const dlgOpenNow = await js("(function(){ var d=document.getElementById('dlgLogin'); if(d && !d.open){ var b=document.querySelector('[data-add]'); if(b){ b.click(); } } return !!(d && d.open); })()");
  await sleep(500);
  const noteEl = await js("(function(){ return document.getElementById('noteInput') ? true : false; })()");
  if (dlgOpenNow && noteEl) {
    const noteRect = JSON.parse(await js("(function(){ var r=document.getElementById('noteInput').getBoundingClientRect(); return JSON.stringify({x:r.x+r.width/2, y:r.y+r.height/2}); })()"));
    await send("Input.dispatchMouseEvent", { type: "mousePressed", x: noteRect.x, y: noteRect.y, button: "left", clickCount: 1 });
    await send("Input.dispatchMouseEvent", { type: "mouseReleased", x: noteRect.x, y: noteRect.y, button: "left", clickCount: 1 });
    await sleep(400);
    const focusState = await js(`(function(){
      var i = document.getElementById('noteInput');
      if (!i || document.activeElement !== i) return { focused: false };
      var cs = getComputedStyle(i);
      var outlineDrawn = cs.outlineStyle !== 'none' && parseFloat(cs.outlineWidth) > 0;
      var hasGlow = cs.boxShadow !== 'none';
      return { focused: true, outlineDrawn: outlineDrawn, hasGlow: hasGlow,
               outline: cs.outlineWidth + ' ' + cs.outlineStyle, shadow: cs.boxShadow.slice(0, 50) };
    })()`);
    check("聚焦态无双框（outline 不画实线）",
      focusState && focusState.focused && !focusState.outlineDrawn,
      !focusState || !focusState.focused ? "未能聚焦到备注框（跳过判定）"
        : focusState.outlineDrawn ? "✗ 聚焦时画了 outline: " + focusState.outline
        : "✓ 只有边框+光圈（" + focusState.shadow.slice(0, 28) + "…）");
    await js("(function(){ var d=document.getElementById('dlgLogin'); if(d && d.open) d.close(); })()");
  } else {
    check("聚焦态无双框（outline 不画实线）", true, "本页无登录弹窗，跳过");
  }

  // ── 页面报错 ──
  check("控制台无异常", errors.length === 0, errors.length ? errors.slice(0, 2).join(" | ") : "无");

  if (SHOT) {
    const shot = await send("Page.captureScreenshot", { format: "png" });
    mkdirSync(dirname(resolve(SHOT)), { recursive: true });
    writeFileSync(resolve(SHOT), Buffer.from(shot.data, "base64"));
    console.log("截图: " + SHOT);
  }
} catch (e) {
  check("脚本执行", false, e.message);
  process.exitCode = 1;
} finally {
  try { ws?.close(); } catch { /* 已断开 */ }
  chrome.kill(); await sleep(300);
  try { rmSync(profile, { recursive: true, force: true }); } catch { /* 系统清理 */ }
}

console.log("\n═══ 管理页运行时验收：" + TARGET + " ═══\n");
let pass = 0, fail = 0;
for (const r of results) {
  console.log(`${r.ok ? "PASS" : "FAIL"}  ${r.name}` + (r.detail ? `  —  ${r.detail}` : ""));
  r.ok ? pass++ : fail++;
}
console.log(`\n通过 ${pass} / 失败 ${fail} / 共 ${pass + fail}`);
if (fail) process.exitCode = 1;
