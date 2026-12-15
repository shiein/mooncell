import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';

// Locate an already-installed Chromium/headless-shell binary. The harness never
// downloads a browser; MOONCELL_TEST_BROWSER_BIN remains the explicit override.
function executable(file) {
  try {
    const st = fs.statSync(file);
    return st.isFile() && (st.mode & 0o111) !== 0;
  } catch (_) {
    return false;
  }
}

function* candidatesIn(root) {
  if (!root || !fs.existsSync(root)) return;
  const entries = fs.readdirSync(root, { withFileTypes: true })
    .filter((d) => d.isDirectory() && /^chromium(?:_headless_shell)?-\d+$/.test(d.name))
    .map((d) => d.name)
    .sort()
    .reverse();
  // Prefer headless-shell because it is the binary used by the live Go integration tests.
  entries.sort((a, b) => (b.includes('headless_shell') ? 1 : 0) - (a.includes('headless_shell') ? 1 : 0));
  const archPart = process.arch === 'arm64' ? 'arm64' : 'x64';
  for (const entry of entries) {
    const base = path.join(root, entry);
    if (entry.includes('headless_shell')) {
      yield path.join(base, `chrome-headless-shell-mac-${archPart}`, 'chrome-headless-shell');
      yield path.join(base, 'chrome-linux', 'headless_shell');
      yield path.join(base, 'chrome-win', 'headless_shell.exe');
    } else {
      yield path.join(base, `chrome-mac-${archPart}`, 'Google Chrome for Testing.app', 'Contents', 'MacOS', 'Google Chrome for Testing');
      yield path.join(base, 'chrome-linux', 'chrome');
      yield path.join(base, 'chrome-win', 'chrome.exe');
    }
  }
}

function locate() {
  if (process.env.MOONCELL_TEST_BROWSER_BIN) {
    return process.env.MOONCELL_TEST_BROWSER_BIN;
  }
  const roots = [
    process.env.PLAYWRIGHT_BROWSERS_PATH,
    path.join(os.homedir(), '.cache', 'ms-playwright'),
    path.join(os.homedir(), 'Library', 'Caches', 'ms-playwright'),
  ].filter(Boolean);
  for (const root of roots) {
    for (const candidate of candidatesIn(root)) {
      if (executable(candidate)) return candidate;
    }
  }
  return '';
}

const found = locate();
if (found && executable(found)) {
  console.log(found);
} else {
  process.exit(1);
}
