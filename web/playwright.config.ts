import { defineConfig, devices } from '@playwright/test';

export default defineConfig({
  testDir: './e2e',
  use: { baseURL: 'http://127.0.0.1:8091', trace: 'retain-on-failure' },
  projects: [
    { name: 'chromium', use: devices['Desktop Chrome'] },
    { name: 'firefox', use: devices['Desktop Firefox'] },
  ],
  webServer: {
    command: 'go run ./cmd/fetchlane serve --listen 127.0.0.1:8091',
    cwd: '..',
    url: 'http://127.0.0.1:8091/healthz',
    timeout: 60_000,
  },
});
