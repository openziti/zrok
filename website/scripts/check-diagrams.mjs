// browser check for the Mermaid diagrams in the production site build.
//
//   yarn build && yarn check:diagrams
//
// Serves ./build on the loopback interface, opens each diagram page in headless Chromium and compares the rendered
// SVG with the Mermaid source in the docs. Every other host is unresolvable, so the result does not depend on the
// network. Set CHROMIUM to the browser binary if it is not found on the PATH.
//
//   --build DIR          check another build directory
//   --screenshots DIR    write a capture of each diagram in each mode and viewport

import { spawn } from 'node:child_process';
import fs from 'node:fs';
import http from 'node:http';
import path from 'node:path';
import { parseArgs } from 'node:util';

const SITE = path.resolve(import.meta.dirname, '..');
const { values: args } = parseArgs({
    options: { build: { type: 'string', default: path.join(SITE, 'build') }, screenshots: { type: 'string' } },
});

const DOCS = '/docs/zrok';
// the 1.0 edition of the OAuth page has no diagram, and its version menu links to the 1.1 edition that does.
const CONTROL = `${DOCS}/1.0/guides/self-hosting/oauth/configuring-oauth/`;
// 'from' is a page with no diagram and a link to 'route', where the client-side navigation starts.
const DIAGRAMS = [
    {
        name: 'dynamic-proxy',
        source: 'docs/self-hosting/frontends/dynamic-proxy.md',
        route: `${DOCS}/self-hosting/frontends/dynamic-proxy/`,
        from: `${DOCS}/self-hosting/frontends/scaling-frontends/`,
    },
    {
        name: 'oauth',
        source: 'docs/self-hosting/oauth/oauth-public-frontend.md',
        route: `${DOCS}/self-hosting/oauth/oauth-public-frontend/`,
        from: `${DOCS}/self-hosting/oauth/integrations/github/`,
    },
    {
        name: 'oauth-1.1',
        source: 'zrok_versioned_docs/version-1.1/guides/self-hosting/oauth/configuring-oauth.md',
        route: `${DOCS}/1.1/guides/self-hosting/oauth/configuring-oauth/`,
        from: CONTROL,
    },
];
const VIEWPORTS = { desktop: { width: 1440, height: 1000 }, narrow: { width: 390, height: 844 } };
const MIN_CONTRAST = 3;

// ---- expectations, read from the Mermaid source ----

const lines = (label) => label.split(/<br\s*\/?>/).map((s) => s.trim().replace(/\s+/g, ' '));

function expectations(file) {
    const blocks = [...fs.readFileSync(path.join(SITE, file), 'utf8').matchAll(/^```mermaid\n([\s\S]*?)^```/gm)];
    if (blocks.length !== 1) throw new Error(`'${file}' has ${blocks.length} mermaid blocks, expected 1`);
    const src = blocks[0][1].split('\n').map((s) => s.trim()).filter(Boolean);
    const type = src.shift();
    if (/^graph\b/.test(type)) return flowchart(src);
    if (type === 'sequenceDiagram') return sequence(src);
    throw new Error(`'${file}' has an unsupported diagram type '${type}'`);
}

function flowchart(src) {
    const e = { type: 'flowchart', nodes: {}, clusters: [], edges: [] };
    for (const line of src) {
        for (const [, id, label] of line.matchAll(/(\w+)\[(.*?)\]/g)) e.nodes[id] = lines(label);
        const cluster = line.match(/^subgraph "(.*)"$/);
        if (cluster) e.clusters.push(cluster[1]);
        const edge = line.match(/^(\w+)(?:\[.*?\])? (-->|-\.->)(?:\|(.*?)\|)? (\w+)$/);
        if (edge) e.edges.push({ from: edge[1], to: edge[4], dotted: edge[2] === '-.->', label: edge[3] ?? '' });
        if (!cluster && !edge && line !== 'end' && !/^\w+\[.*\]$/.test(line)) throw new Error(`cannot read '${line}'`);
    }
    return e;
}

function sequence(src) {
    const e = { type: 'sequence', actors: {}, messages: [], notes: [], sections: [] };
    for (const line of src) {
        let m;
        if ((m = line.match(/^participant (\w+) as (.*)$/))) e.actors[m[1]] = lines(m[2]);
        else if ((m = line.match(/^(\w+)->>(\w+): (.*)$/))) e.messages.push({ from: m[1], to: m[2], text: lines(m[3]) });
        else if ((m = line.match(/^Note over [\w, ]+: (.*)$/))) e.notes.push(...lines(m[1]));
        else if ((m = line.match(/^(?:alt|else) (.*)$/))) e.sections.push(`[${m[1]}]`);
        else if (line !== 'end') throw new Error(`cannot read '${line}'`);
    }
    return e;
}

// ---- what the browser rendered; runs inside the page ----

function inspect() {
    const containers = [...document.querySelectorAll('.docusaurus-mermaid-container')];
    const svg = containers[0]?.querySelector('svg');
    if (!svg) return { diagrams: 0, fallback: document.querySelector('main')?.innerText.slice(0, 300) };
    const text = (el) => el.textContent.trim().replace(/\s+/g, ' ');
    const box = (el) => {
        const { left, top, right, bottom } = el.getBoundingClientRect();
        return { left, top, right, bottom };
    };
    // text grouped by the vertical position it is painted at, for the lines the source separates with <br/>.
    const painted = (el) => {
        const rows = [];
        const walker = document.createTreeWalker(el, NodeFilter.SHOW_TEXT);
        for (let n = walker.nextNode(); n; n = walker.nextNode()) {
            if (!n.data.trim()) continue;
            const range = document.createRange();
            range.selectNodeContents(n);
            const r = range.getBoundingClientRect();
            rows.push({ text: n.data.trim().replace(/\s+/g, ' '), top: r.top, bottom: r.bottom, width: r.width });
        }
        return rows;
    };
    const rgb = (css) => (css.match(/[\d.]+/g) ?? []).map(Number);
    const luminance = (c) => {
        const [r, g, b] = c.map((v) => (v / 255 <= 0.04045 ? v / 255 / 12.92 : ((v / 255 + 0.055) / 1.055) ** 2.4));
        return 0.2126 * r + 0.7152 * g + 0.0722 * b;
    };
    const contrast = (a, b) => {
        const [hi, lo] = [luminance(a), luminance(b)].sort((x, y) => y - x);
        return (hi + 0.05) / (lo + 0.05);
    };
    const page = (() => {
        for (let el = svg; el; el = el.parentElement) {
            const c = rgb(getComputedStyle(el).backgroundColor);
            if (c.length === 3 || c[3] === 1) return c.slice(0, 3);
        }
        return [255, 255, 255];
    })();
    const fill = (el) => rgb(getComputedStyle(el).fill).slice(0, 3);
    const out = {
        diagrams: containers.length,
        error: !!svg.querySelector('.error-icon, .error-text'),
        theme: document.documentElement.dataset.theme,
        page,
        contrasts: [],
        svg: box(svg),
        container: box(containers[0]),
        viewport: document.documentElement.clientWidth,
        ids: [...document.querySelectorAll('[id]')].map((n) => n.id),
    };
    const markerOk = (el) => {
        const id = el.getAttribute('marker-end')?.match(/^url\(#(.*)\)$/)?.[1];
        return !!id && !!svg.querySelector(`marker[id="${id}"] path`);
    };

    if (svg.getAttribute('aria-roledescription')?.startsWith('flowchart')) {
        out.type = 'flowchart';
        out.nodes = [...svg.querySelectorAll('g.node')].map((g) => {
            const shape = g.querySelector('.label-container');
            const label = g.querySelector('.nodeLabel');
            out.contrasts.push([text(g), contrast(rgb(getComputedStyle(label).color).slice(0, 3), fill(shape))]);
            return { id: g.id.match(/flowchart-(\w+)-\d+$/)?.[1], rows: painted(label), box: box(shape) };
        });
        out.clusters = [...svg.querySelectorAll('g.cluster .cluster-label')].map(text);
        const labels = Object.fromEntries(
            [...svg.querySelectorAll('.edgeLabels [data-id]')].map((g) => [g.dataset.id, text(g)]),
        );
        out.edges = [...svg.querySelectorAll('path.flowchart-link')].map((p) => {
            const at = (d) => {
                const { x, y } = p.getPointAtLength(d).matrixTransform(p.getScreenCTM());
                return { x, y };
            };
            const [, from, to] = p.dataset.id.match(/^L_([^_]+)_([^_]+)_\d+$/);
            const s = getComputedStyle(p);
            return {
                from, to, label: labels[p.dataset.id] ?? '', dotted: !/^(none|0(px)?)$/.test(s.strokeDasharray),
                start: at(0), end: at(p.getTotalLength()), marker: markerOk(p), stroked: s.stroke !== 'none',
            };
        });
    } else {
        out.type = svg.getAttribute('aria-roledescription');
        const rows = (sel) =>
            [...svg.querySelectorAll(sel)].map((t) => {
                const { top, bottom, width, left, right } = t.getBoundingClientRect();
                return { text: text(t), top, bottom, width, center: (left + right) / 2, color: fill(t.querySelector('tspan') ?? t) };
            });
        out.lifelines = Object.fromEntries(
            [...svg.querySelectorAll('line.actor-line')].map((l) => [l.getAttribute('name'), (box(l).left + box(l).right) / 2]),
        );
        out.actors = [...svg.querySelectorAll('rect.actor')].map((r) => {
            const b = box(r);
            const own = rows('text.actor').filter((t) => t.top >= b.top - 1 && t.bottom <= b.bottom + 1 && t.center > b.left && t.center < b.right);
            own.forEach((t) => out.contrasts.push([t.text, contrast(t.color, fill(r))]));
            return { name: r.getAttribute('name'), rows: own };
        });
        out.messageText = rows('text.messageText');
        out.messageText.forEach((t) => out.contrasts.push([t.text, contrast(t.color, page)]));
        out.notes = rows('text.noteText').map((t) => t.text);
        out.sections = rows('text.loopText, text.sectionTitle');
        out.sections.forEach((t) => out.contrasts.push([t.text, contrast(t.color, page)]));
        out.messages = [...svg.querySelectorAll('.messageLine0, .messageLine1')].map((l) => {
            const at = (d) => {
                const { x, y } = l.getPointAtLength(d).matrixTransform(l.getScreenCTM());
                return { x, y };
            };
            return { start: at(0), end: at(l.getTotalLength()), marker: markerOk(l), stroked: getComputedStyle(l).stroke !== 'none' };
        });
    }
    return out;
}

// ---- comparison ----

const same = (a, b) => JSON.stringify(a) === JSON.stringify(b);
const sorted = (a) => [...a].sort();

function compare(want, got) {
    const bad = [];
    const check = (ok, message) => ok || bad.push(message);
    if (got.diagrams !== 1) return [`found ${got.diagrams} rendered diagrams, expected 1; page shows '${got.fallback}'`];
    check(!got.error, 'Mermaid rendered its error image');
    check(got.type === want.type, `diagram type is '${got.type}', expected '${want.type}'`);
    if (bad.length) return bad;

    const scale = (got.svg.right - got.svg.left) / 1000;
    const near = (p, b, by) => p.x > b.left - by && p.x < b.right + by && p.y > b.top - by && p.y < b.bottom + by;
    const stacked = (rows, label) => {
        for (let i = 1; i < rows.length; i++)
            check(rows[i].top > rows[i - 1].top + 1, `'${rows[i].text}' is not on a new line in ${label}`);
        rows.forEach((r) => check(r.width > 0 && r.bottom > r.top, `'${r.text}' in ${label} has no size`));
    };

    if (want.type === 'flowchart') {
        check(same(sorted(got.nodes.map((n) => n.id)), sorted(Object.keys(want.nodes))), `nodes are ${got.nodes.map((n) => n.id)}`);
        for (const n of got.nodes) {
            check(same(n.rows.map((r) => r.text), want.nodes[n.id]), `node '${n.id}' reads '${n.rows.map((r) => r.text).join(' / ')}'`);
            stacked(n.rows, `node '${n.id}'`);
        }
        check(same(sorted(got.clusters), sorted(want.clusters)), `subgraphs are '${got.clusters}'`);
        const key = (e) => `${e.from} ${e.dotted ? '-.->' : '-->'} ${e.to} |${e.label}|`;
        const [have, need] = [sorted(got.edges.map(key)), sorted(want.edges.map(key))];
        need.filter((k) => !have.includes(k)).forEach((k) => check(false, `missing edge '${k}'`));
        have.filter((k) => !need.includes(k)).forEach((k) => check(false, `unexpected edge '${k}'`));
        check(have.length === need.length, `${have.length} edges, expected ${need.length}`);
        const boxes = Object.fromEntries(got.nodes.map((n) => [n.id, n.box]));
        for (const e of got.edges) {
            check(boxes[e.from] && near(e.start, boxes[e.from], 8 * scale + 1), `edge '${key(e)}' does not start at '${e.from}'`);
            check(boxes[e.to] && near(e.end, boxes[e.to], 8 * scale + 1), `edge '${key(e)}' does not end at '${e.to}'`);
            check(e.marker && e.stroked, `edge '${key(e)}' has no line or arrowhead`);
        }
    } else {
        const names = Object.keys(want.actors);
        check(same(sorted(Object.keys(got.lifelines)), sorted(names)), `lifelines are '${Object.keys(got.lifelines)}'`);
        check(got.actors.length === 2 * names.length, `${got.actors.length} participant boxes, expected ${2 * names.length}`);
        for (const a of got.actors) {
            check(same(a.rows.map((r) => r.text), want.actors[a.name]), `participant '${a.name}' reads '${a.rows.map((r) => r.text).join(' / ')}'`);
            stacked(a.rows, `participant '${a.name}'`);
        }
        check(same(got.notes, want.notes), `notes are '${got.notes}'`);
        check(same(sorted(got.sections.map((s) => s.text)), sorted(want.sections)), `sections are '${got.sections.map((s) => s.text)}'`);
        check(got.messages.length === want.messages.length, `${got.messages.length} messages, expected ${want.messages.length}`);
        const text = got.messageText.map((t) => t.text);
        check(same(text, want.messages.flatMap((m) => m.text)), `message text is '${text.join(' / ')}'`);
        if (bad.length) return bad;
        let i = 0;
        want.messages.forEach((m, n) => {
            const rows = got.messageText.slice(i, (i += m.text.length));
            stacked(rows, `message ${n + 1}`);
            const { start, end, marker, stroked } = got.messages[n];
            const label = `message '${m.text[0]}'`;
            check(Math.abs(start.x - got.lifelines[m.from]) < 8 * scale + 1, `${label} does not start at '${m.from}'`);
            check(Math.abs(end.x - got.lifelines[m.to]) < 8 * scale + 1, `${label} does not end at '${m.to}'`);
            check(rows.at(-1).top < Math.max(start.y, end.y), `${label} is not above its arrow`);
            check(marker && stroked, `${label} has no line or arrowhead`);
        });
    }
    for (const [label, ratio] of got.contrasts)
        check(ratio >= MIN_CONTRAST, `'${label}' has a contrast of ${ratio.toFixed(2)} in ${got.theme} mode`);
    check(got.svg.right - got.svg.left > 100 && got.svg.bottom - got.svg.top > 100, 'the diagram has no useful size');
    check(got.container.left >= -1 && got.container.right <= got.viewport + 1, 'the diagram overflows the viewport');
    check(got.svg.left >= got.container.left - 1 && got.svg.right <= got.container.right + 1, 'the diagram overflows its container');
    const repeated = got.ids.filter((id, n) => id.includes('mermaid') && got.ids.indexOf(id) !== n);
    check(!repeated.length, `repeated ids '${repeated}'`);
    return bad;
}

// ---- static server and Chromium driver ----

const MIME = {
    '.html': 'text/html', '.js': 'text/javascript', '.css': 'text/css', '.svg': 'image/svg+xml', '.json': 'application/json',
    '.png': 'image/png', '.woff2': 'font/woff2',
};

async function serve(dir) {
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

async function launch() {
    // under node_modules because the snap build of Chromium cannot use /tmp or a hidden directory in $HOME.
    const cache = path.join(SITE, 'node_modules', '.cache');
    fs.mkdirSync(cache, { recursive: true });
    const profile = fs.mkdtempSync(path.join(cache, 'check-diagrams-'));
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

async function openPage(browser, origin) {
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
        send, evaluate, until, problems,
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

// ---- the check ----

const SVG = `document.querySelector('.docusaurus-mermaid-container svg')`;
let failures = 0;

function report(what, problems) {
    console.log(`${problems.length ? 'FAIL' : 'ok  '} ${what}`);
    for (const p of problems) console.log(`       ${p}`);
    if (problems.length) failures++;
}

async function step(page, what, run) {
    page.problems.length = 0;
    let problems;
    try {
        problems = (await run()) ?? [];
    } catch (e) {
        problems = [e.message];
    }
    report(what, [...problems, ...page.problems]);
}

async function rendered(page, want) {
    await page.until(`!!${SVG}`, 'the diagram').catch(() => {});
    await page.evaluate('document.fonts.ready.then(() => new Promise((r) => requestAnimationFrame(() => requestAnimationFrame(r))))');
    return compare(want, await page.evaluate(`(${inspect})()`));
}

async function setTheme(page, theme) {
    if ((await page.evaluate('document.documentElement.dataset.theme')) === theme) return;
    const before = await page.evaluate(`${SVG}?.id + ${SVG}?.outerHTML.length`);
    // the toggle is in the closed sidebar on a narrow screen, where a click still reaches it.
    for (let i = 0; i < 3 && (await page.evaluate('document.documentElement.dataset.theme')) !== theme; i++) {
        await page.evaluate(`document.querySelector('button[class*="toggleButton"]').click()`);
        await new Promise((r) => setTimeout(r, 200));
    }
    await page.until(`document.documentElement.dataset.theme === '${theme}' && ${SVG}?.id + ${SVG}?.outerHTML.length !== '${before}'`, `${theme} mode`);
}

async function capture(page, name) {
    if (!args.screenshots) return;
    fs.mkdirSync(args.screenshots, { recursive: true });
    const clip = await page.evaluate(`(() => { ${SVG}.scrollIntoView({ block: 'start' }); const r = ${SVG}.getBoundingClientRect(); return { x: r.x + scrollX, y: r.y + scrollY, width: r.width, height: r.height, scale: 1 }; })()`);
    const { data } = await page.send('Page.captureScreenshot', { format: 'png', captureBeyondViewport: true, clip });
    fs.writeFileSync(path.join(args.screenshots, `${name}.png`), Buffer.from(data, 'base64'));
}

const site = await serve(args.build);
const browser = await launch();
try {
    for (const { name, source, route } of DIAGRAMS) {
        const want = expectations(source);
        for (const [size, viewport] of Object.entries(VIEWPORTS)) {
            const page = await openPage(browser, site.origin);
            await page.viewport(viewport);
            const fills = {};
            await step(page, `${name} ${size}: first load`, async () => {
                await page.goto(route);
                return rendered(page, want);
            });
            for (const theme of ['dark', 'light']) {
                await step(page, `${name} ${size}: ${theme} mode`, async () => {
                    await setTheme(page, theme);
                    const problems = await rendered(page, want);
                    fills[theme] = await page.evaluate(`getComputedStyle(${SVG}.querySelector('.label-container, rect.actor')).fill`);
                    await capture(page, `${name}-${size}-${theme}`);
                    return problems;
                });
            }
            report(`${name} ${size}: colors follow the mode`, fills.dark && fills.dark !== fills.light ? [] : [`dark is '${fills.dark}', light is '${fills.light}'`]);
            await step(page, `${name} ${size}: reload`, async () => {
                await page.reload();
                return rendered(page, want);
            });
            await page.close();
        }
    }

    for (const { name, source, route, from } of DIAGRAMS) {
        const want = expectations(source);
        const page = await openPage(browser, site.origin);
        await page.viewport(VIEWPORTS.desktop);
        await step(page, `${name}: no diagram on '${from}'`, async () => {
            await page.goto(from);
            const got = await page.evaluate(`({ title: document.querySelector('main h1')?.textContent, diagrams: document.querySelectorAll('.docusaurus-mermaid-container').length })`);
            return got.title && got.diagrams === 0 ? [] : [`title '${got.title}', ${got.diagrams} diagrams`];
        });
        await page.evaluate('window.sameDocument = true');
        const navigate = async (action, to) => {
            await page.evaluate(action);
            await page.until(`location.pathname === ${JSON.stringify(to)}`, `'${to}'`);
            return (await page.evaluate('window.sameDocument === true')) ? [] : ['the browser loaded a new document'];
        };
        await step(page, `${name}: follow a link to the diagram`, async () => [
            ...(await navigate(`document.querySelector('a[href="${route}"]').click()`, route)),
            ...(await rendered(page, want)),
        ]);
        await step(page, `${name}: back`, async () => {
            const problems = await navigate('history.back()', from);
            await page.until(`!document.querySelector('.docusaurus-mermaid-container')`, 'the diagram to go away');
            return problems;
        });
        await step(page, `${name}: forward`, async () => [
            ...(await navigate('history.forward()', route)),
            ...(await rendered(page, want)),
        ]);
        await page.close();
    }
} finally {
    await browser.close();
    site.close();
}
console.log(failures ? `${failures} checks failed` : 'all checks passed');
process.exitCode = failures ? 1 : 0;
