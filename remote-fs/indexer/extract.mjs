import fs from 'node:fs';
import puppeteer from 'puppeteer-core';

const targetUrl = process.env.TARGET_URL || 'http://127.0.0.1:3001/?index_export=1';
const outPath = process.env.OUT_PATH || '/out/00-main.db';
const chromePath = process.env.CHROME_PATH || '/usr/bin/chromium';
const exportTimeoutMs = Number(process.env.EXPORT_TIMEOUT_MS || 240000);

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

async function main() {
  const browser = await puppeteer.launch({
    executablePath: chromePath,
    headless: true,
    args: [
      '--no-sandbox',
      '--disable-setuid-sandbox',
      '--disable-dev-shm-usage',
      '--disable-gpu',
      '--no-first-run',
      '--no-default-browser-check',
      '--window-size=1400,900',
    ],
  });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(exportTimeoutMs);
    page.setDefaultNavigationTimeout(exportTimeoutMs);

    console.log(`[indexer] navigate ${targetUrl}`);
    await page.goto(targetUrl, { waitUntil: 'domcontentloaded', timeout: exportTimeoutMs });

    await page.waitForFunction(
      () => typeof window.__logseqExportIndex === 'function',
      { timeout: exportTimeoutMs, polling: 1000 }
    );
    await page.waitForFunction(
      () => window.__logseqIndexReady === true,
      { timeout: exportTimeoutMs, polling: 1000 }
    );
    await sleep(1500);

    const totalChars = await page.evaluate(() => {
      const fn = window.__logseqExportIndex;
      if (typeof fn !== 'function') throw new Error('export hook missing');
      const s = fn();
      if (typeof s !== 'string') throw new Error(`export hook returned ${typeof s}`);
      window.__logseqIndexData = s;
      return s.length;
    });
    if (!Number.isFinite(totalChars) || totalChars < 1000000) {
      throw new Error(`unexpected export length: ${totalChars}`);
    }
    console.log(`[indexer] exported transit string chars=${totalChars}`);

    // Fetch in bounded chunks to avoid one giant CDP response; keep UTF-8
    // surrogate pairs intact by trimming chunk end when needed.
    const chunkSize = 4 * 1024 * 1024;
    const fd = fs.openSync(outPath, 'w');
    let writtenBytes = 0;
    try {
      let pos = 0;
      while (pos < totalChars) {
        const part = await page.evaluate((start, size) => {
          const s = window.__logseqIndexData;
          const total = s.length;
          let end = Math.min(start + size, total);
          if (end < total) {
            const code = s.charCodeAt(end - 1);
            if (code >= 0xd800 && code <= 0xdbff) end -= 1;
          }
          return { chunk: s.slice(start, end), next: end };
        }, pos, chunkSize);
        if (!part.chunk || part.next <= pos) {
          throw new Error(`invalid chunk at ${pos}`);
        }
        const buf = Buffer.from(part.chunk, 'utf8');
        fs.writeSync(fd, buf);
        writtenBytes += buf.length;
        pos = part.next;
      }
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
    const stat = fs.statSync(outPath);
    console.log(JSON.stringify({
      ok: true,
      chars: totalChars,
      bytes: stat.size,
      writtenBytes,
      outPath,
    }));
  } finally {
    await browser.close().catch(() => {});
  }
}

main().catch((err) => {
  console.error('[indexer] failed:', err && err.stack ? err.stack : String(err));
  process.exit(1);
});
