#!/usr/bin/env node
/*
 * wba_turing_token.cjs — 通过本机官方 WorkBuddyAI 桌面端（Electron runtime）内置的
 * Turing Shield SDK 现取 X-Device-Token，stdout 只输出 token 一行。
 *
 * 用途：F2A upstream.device_token_cmd 调用；F2A 自带 5 分钟缓存，命令失败/缺失时
 * 优雅降级不注入，不影响聊天主流程。
 *
 * 为什么用 WorkBuddyAI-app.exe + ELECTRON_RUN_AS_NODE=1 而不是普通 node：
 *   1. 直接加载官方安装包自带的 native/turing-sdk（overseas 变体），不依赖仓库副本；
 *   2. 进程是官方 Electron 二进制（不启动 GUI、不读写登录态、不刷新 token，仅跑 -e 脚本），
 *      与现代桌面端生成 token 的运行环境一致。
 *
 * 安装位发现顺序：WORKBUDDY_AI_HOME 环境变量 → 常见盘符 workbutty\WorkBuddyAI →
 * C:\Program Files\WorkBuddyAI / %LOCALAPPDATA%\Programs\WorkBuddyAI。
 * 也支持 WORKBUDDY_AI_APP_EXE 直接指定 WorkBuddyAI-app.exe。
 */
'use strict';

const fs = require('node:fs');
const path = require('node:path');
const cp = require('node:child_process');
const os = require('node:os');

function existingDir(p) {
  try {
    return fs.statSync(p).isDirectory();
  } catch {
    return false;
  }
}

function versionDirs(root) {
  const versionsRoot = path.join(root, 'versions');
  if (!existingDir(versionsRoot)) return [];
  return fs
    .readdirSync(versionsRoot, { withFileTypes: true })
    .filter((d) => d.isDirectory())
    .map((d) => d.name)
    .sort((a, b) => {
      const pa = a.split('.').map((n) => parseInt(n, 10) || 0);
      const pb = b.split('.').map((n) => parseInt(n, 10) || 0);
      for (let i = 0; i < Math.max(pa.length, pb.length); i++) {
        const diff = (pb[i] || 0) - (pa[i] || 0);
        if (diff) return diff;
      }
      return b.localeCompare(a);
    })
    .map((name) => path.join(versionsRoot, name));
}

function candidateVersionDirs() {
  const out = [];
  const explicitExe = (process.env.WORKBUDDY_AI_APP_EXE || '').trim();
  if (explicitExe) {
    // .../versions/<ver>/WorkBuddyAI-app.exe → .../versions/<ver>
    out.push(path.dirname(explicitExe));
  }
  const roots = [];
  const home = (process.env.WORKBUDDY_AI_HOME || '').trim();
  if (home) roots.push(home);
  for (const drive of ['F:', 'C:', 'D:', 'E:', 'G:', 'H:']) {
    roots.push(`${drive}\\workbutty\\WorkBuddyAI`);
    roots.push(`${drive}\\WorkBuddyAI`);
  }
  if (process.env.LOCALAPPDATA) {
    roots.push(path.join(process.env.LOCALAPPDATA, 'Programs', 'WorkBuddyAI'));
  }
  if (process.env.ProgramFiles) {
    roots.push(path.join(process.env.ProgramFiles, 'WorkBuddyAI'));
  }
  for (const root of roots) {
    if (existingDir(root)) out.push(...versionDirs(root));
  }
  // 去重（保持顺序：高版本优先）
  const seen = new Set();
  return out.filter((d) => {
    const key = d.toLowerCase();
    if (seen.has(key)) return false;
    seen.add(key);
    return true;
  });
}

function resolveInstall() {
  for (const verDir of candidateVersionDirs()) {
    const exe = path.join(verDir, 'WorkBuddyAI-app.exe');
    const sdkDir = path.join(verDir, 'resources', 'app.asar.unpacked', 'native', 'turing-sdk');
    const productJson = path.join(verDir, 'resources', 'app.asar.unpacked', 'cli', 'product.json');
    if (!fs.existsSync(exe) || !existingDir(sdkDir) || !fs.existsSync(productJson)) continue;
    try {
      const product = JSON.parse(fs.readFileSync(productJson, 'utf8'));
      const channelId = Number(product?.config?.turingSdk?.channelId);
      const productName = product?.applicationName || product?.productName || 'workbuddy-ai';
      const version = path.basename(verDir);
      if (!Number.isInteger(channelId) || channelId <= 0) continue;
      return { exe, sdkDir, channelId, productName, version };
    } catch {
      // 坏掉的版本目录接着试下一个
    }
  }
  return null;
}

function main() {
  const install = resolveInstall();
  if (!install) {
    process.stderr.write('WorkBuddyAI install + Turing SDK not found\n');
    process.exit(2);
  }
  const inner = `const sdk=require(${JSON.stringify(install.sdkDir)});` +
    `(async()=>{sdk.configure(${install.channelId},${JSON.stringify(install.productName)},${JSON.stringify(install.version)});` +
    `const t=await sdk.fetchDeviceToken({usingCachedMessage:true,includesOutdatedMessage:true,includesDeviceInfo:true,timeoutMs:15000});` +
    `process.stdout.write(String(t||''));})().catch(e=>{process.stderr.write(String(e&&e.stack||e));process.exit(1);});`;

  let stdout;
  try {
    stdout = cp.execFileSync(install.exe, ['-e', inner], {
      env: { ...process.env, ELECTRON_RUN_AS_NODE: '1' },
      windowsHide: true,
      timeout: 20000,
      maxBuffer: 1024 * 1024,
      encoding: 'utf8',
      stdio: ['ignore', 'pipe', 'pipe'],
    });
  } catch (e) {
    process.stderr.write(`turing token fetch failed: ${e && e.message ? e.message : e}\n`);
    process.exit(1);
  }
  // Electron run-as-node 可能把 crashpad 提示写 stderr；stdout 只认 v3: 那一行。
  const token = String(stdout || '')
    .split(/\r?\n/)
    .map((s) => s.trim())
    .find((s) => s.startsWith('v3:') && s.length >= 300 && s.length <= 4096);
  if (!token) {
    process.stderr.write('turing SDK returned no valid v3 token\n');
    process.exit(1);
  }
  process.stdout.write(token);
}

main();