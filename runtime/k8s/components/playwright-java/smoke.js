// CI smoke test of the Playwright Java toolchain image (containers.yml).
// Launches the installed Chromium through the same Playwright version that a
// repository's Java tests use, renders a local page and checks that the
// network is unreachable. Runs offline, as uid 1000, with a read-only root.
'use strict';
const { chromium } = require('/opt/playwright-driver');

async function main() {
  const browser = await chromium.launch({ headless: true, timeout: 60000 });
  try {
    const page = await browser.newPage();
    await page.setContent('<main><h1 id="t">ai-sdlc</h1><script>document.getElementById("t").textContent += " ok"</script></main>');
    const text = await page.textContent('#t');
    if (text !== 'ai-sdlc ok') throw new Error('unexpected page text: ' + text);
    let offline = false;
    try {
      await page.goto('https://example.com/', { timeout: 10000 });
    } catch (error) {
      offline = true;
    }
    if (!offline) throw new Error('the browser reached the network');
    console.log(JSON.stringify({ browser: 'chromium', version: browser.version(), page: text, offline }));
  } finally {
    await browser.close();
  }
}

main().catch((error) => {
  console.error(error && error.message ? error.message : String(error));
  process.exit(1);
});
