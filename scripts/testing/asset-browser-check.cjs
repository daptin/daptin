// Invoked by TestAssetPassiveDeliveryRealE2E with a disposable server and profile.
const fs = require('node:fs');
(async () => {
  const input = JSON.parse(fs.readFileSync(0, 'utf8'));
  const { chromium } = require(input.playwrightModule);
  const browser = await chromium.launch({ channel: 'chrome', headless: true });
  try {
    const context = await browser.newContext({ acceptDownloads: true });
    await context.addCookies([{ name: 'token', value: input.token, url: input.baseURL,
      httpOnly: true, sameSite: 'Strict' }]);
    const page = await context.newPage();
    const privilegedRequests = [];
    context.on('request', request => {
      if (new URL(request.url()).pathname === '/_config') privilegedRequests.push(request.url());
    });
    const download = page.waitForEvent('download');
    await page.goto(input.assetURL).catch(error => {
      if (!/ERR_ABORTED|Download is starting/.test(error.message)) throw error;
    });
    const file = await download;
    if (file.suggestedFilename() !== 'attack.svg') throw new Error('unexpected download filename');
    const downloaded = fs.readFileSync(await file.path(), 'utf8');
    if (!downloaded.includes("fetch('/_config')")) throw new Error('test payload missing');
    // Allow any unintended navigation or script request to become observable.
    await page.waitForTimeout(500);
    if (privilegedRequests.length) throw new Error('asset script reached privileged endpoint');
    if (await page.evaluate(() => document.body?.dataset.executed === 'yes')) throw new Error('asset script executed');
    await page.goto(input.pngURL);
    await page.waitForFunction(() => document.querySelector('img')?.naturalWidth === 1);
    await page.goto(input.wavURL);
    await page.waitForFunction(() => document.querySelector('video,audio')?.readyState >= 1, null, { timeout: 5000 }).catch(async error => {
      const state = await page.evaluate(() => {
        const media = document.querySelector('video,audio');
        return { html: document.body.innerHTML, ready: media?.readyState, network: media?.networkState, error: media?.error?.message };
      });
      throw new Error(`${error.message}: ${JSON.stringify(state)}`);
    });
    console.log('Chromium: attacker-token lure downloaded; no script execution or privileged requests.');
  } finally {
    await browser.close();
  }
})().catch(error => { console.error(error); process.exitCode = 1; });
