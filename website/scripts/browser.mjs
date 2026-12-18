// shared helpers for the browser checks: a static server for a build on the loopback interface, a headless Chromium
// driven over the DevTools pipe, and pass/fail reporting. Every host other than 127.0.0.1 is unresolvable in the
// browser, so no check depends on, or reaches, the network.

import { spawn } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';

const SITE = path.resolve(import.meta.dirname, '..');

export const VIEWPORTS = { desktop: { width: 1440, height: 1000 }, narrow: { width: 390, height: 844 } };

const MIME = {
    '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.json': 'application/json',
    '.png': 'image/png', '.woff2': 'font/woff2',
};

export async function serve(dir) {
    const root = path.resolve(dir);
    const server = http.createServer((req, res) => {
        let file = path.join(root, path.normalize(decodeURIComponent(new URL(req.url, 'http://localhost').pathname)));
        if (fs.existsSync(file) && fs.statSync(file).isDirectory()) file = path.join(file, 'index.html');
        if (!file.startsWith(root + path.sep) || !fs.existsSync(file)) return res.writeHead(404).end();
        res.writeHead(200, { 'content-type': MIME[path.extname(file)] ?? 'application/octet-stream' });
        fs.createReadStream(file).pipe(res);
    });
    await new Promise((done) => server.listen(0, '127.0.0.1', done));
    return { origin: `http://127.0.0.1:${server.address().port}`, close: () => server.close() };
}

function findChromium() {
    if (process.env.CHROMIUM) return process.env.CHROMIUM;
    for (const name of ['chromium', 'chromium-browser', 'google-chrome', 'google-chrome-stable', 'chrome'])
        for (const dir of process.env.PATH.split(path.delimiter))
            if (fs.existsSync(path.join(dir, name))) return path.join(dir, name);
    throw new Error('no Chromium found; set CHROMIUM to the browser binary');
}

export async function launch() {
    // under node_modules because the snap build of Chromium cannot use /tmp or a hidden directory in $HOME.
    const cache = path.join(SITE, 'node_modules', '.cache');
    fs.mkdirSync(cache, { recursive: true });
    const profile = fs.mkdtempSync(path.join(cache, 'check-browser-'));
    const proc = spawn(findChromium(), [
        '--headless=new', '--remote-debugging-pipe', `--user-data-dir=${profile}`, '--no-first-run', '--hide-scrollbars',
        '--disable-background-networking', '--disable-component-update', '--disable-sync',
        '--host-resolver-rules=MAP * ~NOTFOUND , EXCLUDE 127.0.0.1', 'about:blank',
    ], { stdio: ['ignore', 'ignore', 'ignore', 'pipe', 'pipe'] });
    const pending = new Map();
    const listeners = new Set();
    let last = 0;
    let buffer = '';
    const exited = new Promise((done) => {
        const end = (why) => {
            for (const { fail } of pending.values()) fail(new Error(`Chromium stopped: ${why}`));
            pending.clear();
            done();
        };
        proc.on('exit', (code) => end(`exit code ${code}`));
        proc.on('error', (e) => end(e.message));
    });
    proc.stdio[3].on('error', () => {});
    proc.stdio[4].setEncoding('utf8').on('data', (chunk) => {
        const messages = (buffer + chunk).split('\0');
        buffer = messages.pop();
        for (const m of messages.map((s) => JSON.parse(s))) {
            if (!m.id) listeners.forEach((f) => f(m));
            else if (m.error) pending.get(m.id)?.fail(new Error(m.error.message));
            else pending.get(m.id)?.done(m.result);
            pending.delete(m.id);
        }
    });
    const send = (method, params = {}, sessionId) =>
        new Promise((done, fail) => {
            pending.set(++last, { done, fail });
            proc.stdio[3].write(JSON.stringify({ id: last, method, params, sessionId }) + '\0');
        });
    const close = async () => {
        send('Browser.close').catch(() => {});
        const timer = setTimeout(() => proc.kill('SIGKILL'), 5000);
        await exited;
        clearTimeout(timer);
        fs.rmSync(profile, { recursive: true, force: true, maxRetries: 5, retryDelay: 200 });
    };
    return { send, listeners, close };
}

export async function openPage(browser, origin) {
    const { browserContextId } = await browser.send('Target.createBrowserContext');
    const { targetId } = await browser.send('Target.createTarget', { url: 'about:blank', browserContextId });
    const { sessionId } = await browser.send('Target.attachToTarget', { targetId, flatten: true });
    const send = (method, params) => browser.send(method, params, sessionId);
    const problems = [];
    const urls = new Map();
    const local = (url) => url?.startsWith(origin);
    const listen = ({ method, params: p, sessionId: s }) => {
        if (s !== sessionId) return;
        if (method === 'Runtime.exceptionThrown') problems.push(`exception: ${p.exceptionDetails.exception?.description ?? p.exceptionDetails.text}`);
        if (method === 'Runtime.consoleAPICalled' && ['error', 'assert'].includes(p.type))
            problems.push(`console.${p.type}: ${p.args.map((a) => a.value ?? a.description).join(' ')}`);
        if (method === 'Log.entryAdded' && p.entry.level === 'error' && (!p.entry.url || local(p.entry.url))) problems.push(`log: ${p.entry.text}`);
        if (method === 'Network.requestWillBeSent') urls.set(p.requestId, p.request.url);
        if (method === 'Network.responseReceived' && local(p.response.url) && p.response.status >= 400)
            problems.push(`${p.response.status} for ${p.response.url}`);
        if (method === 'Network.loadingFailed' && !p.canceled && local(urls.get(p.requestId))) problems.push(`${p.errorText} for ${urls.get(p.requestId)}`);
    };
    browser.listeners.add(listen);
    for (const domain of ['Page', 'Runtime', 'Log', 'Network']) await send(`${domain}.enable`);
    const evaluate = async (expression) => {
        const r = await send('Runtime.evaluate', { expression, returnByValue: true, awaitPromise: true });
        if (r.exceptionDetails) throw new Error(r.exceptionDetails.exception?.description ?? r.exceptionDetails.text);
        return r.result.value;
    };
    // a navigation replaces the page's context, so an evaluation that fails while one is under way is retried.
    const until = async (expression, what, timeout = 15000) => {
        for (const end = Date.now() + timeout; Date.now() < end; await new Promise((r) => setTimeout(r, 100)))
            if (await evaluate(expression).catch(() => false)) return;
        throw new Error(`timed out waiting for ${what}`);
    };
    const ready = `document.readyState === 'complete' && document.documentElement.dataset.hasHydrated === 'true'`;
    return {
        send, evaluate, until, problems, origin, sessionId,
        viewport: (v) => send('Emulation.setDeviceMetricsOverride', { ...v, deviceScaleFactor: 1, mobile: v.width < 500 }),
        goto: async (route) => {
            await send('Page.navigate', { url: origin + route });
            await until(`location.pathname === ${JSON.stringify(route)} && ${ready}`, `'${route}'`);
        },
        reload: async () => {
            await evaluate('window.beforeReload = true');
            await send('Page.reload');
            await until(`!window.beforeReload && ${ready}`, 'the reload');
        },
        close: async () => {
            browser.listeners.delete(listen);
            await browser.send('Target.disposeBrowserContext', { browserContextId });
        },
    };
}

// ---- reporting ----

let failures = 0;

export const failed = () => failures;

export function report(what, problems) {
    console.log(`${problems.length ? 'FAIL' : 'ok  '} ${what}`);
    for (const p of problems) console.log(`       ${p}`);
    if (problems.length) failures++;
}

export async function step(page, what, run) {
    page.problems.length = 0;
    let problems;
    try {
        problems = (await run()) ?? [];
    } catch (e) {
        problems = [e.message];
    }
    report(what, [...problems, ...page.problems]);
}
