import { defineConfig } from '@playwright/test';

// 独立远程浏览器 HTTPS/WSS E2E。所有服务由 e2e/run-remote-browser-https.sh 以
// 临时目录、自签名 loopback 证书、真实 Worker/Chromium 与隔离 OA 站点启动；
// 默认 HTTP playwright.config.js 不被修改或复用。
export default defineConfig({
  testDir: './e2e/remote-browser',
  testMatch: /\.rb\.js$/,
  timeout: 90000,
  expect: { timeout: 10000 },
  fullyParallel: false,
  workers: 1,
  retries: 0,
  reporter: [['list']],
  use: {
    headless: true,
    ignoreHTTPSErrors: true,
    viewport: { width: 1280, height: 760 },
    actionTimeout: 8000,
    trace: 'retain-on-failure',
    screenshot: 'only-on-failure',
  },
  projects: [
    {
      name: 'https-main',
      testIgnore: /a09/,
      use: { baseURL: process.env.RB_E2E_MAIN_URL },
    },
    {
      name: 'https-idle',
      testMatch: /a09/,
      use: { baseURL: process.env.RB_E2E_IDLE_URL },
    },
  ],
});
