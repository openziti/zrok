// browser check for content that the production site build generates from the site's sources.
//
//   yarn build && yarn check:content
//
// Serves ./build on the loopback interface and opens it in headless Chromium. Every other host is unresolvable, so the
// result does not depend on the network. Set CHROMIUM to the browser binary if it is not found on the PATH.
//
// - Images. Docusaurus reads the size of every image a page includes and writes it into the page. Each of those
//   images, on every page, has to declare a width and height, and they have to match the image the browser decodes.
// - YAML examples. The install pages import an Ansible playbook from a .yaml file, which yaml-loader parses during
//   the build, and src/components/cat-yaml.jsx writes back out as YAML with js-yaml, once on the server and again in
//   the browser. The two renderings have to match, and every key, value and list item of the source file has to
//   appear in order, quoted or unquoted, on one line or folded across several.
// - Stylesheet images. The CSS minifier rewrites SVG images that are inlined in the stylesheets. Each one has to
//   decode and draw something.
// - Licences. The bundle carries js-yaml without a licence comment, so the build publishes its licence as a file. It
//   has to be served, and match the licence of the copy installed for the bundle. This needs the site's node_modules.
//
//   --build DIR          check another build directory

import fs from 'node:fs';
import { createRequire } from 'node:module';
import path from 'node:path';
import { parseArgs } from 'node:util';

import { failed, launch, openPage, report, serve, step } from './browser.mjs';

const SITE = path.resolve(import.meta.dirname, '..');
const { values: args } = parseArgs({ options: { build: { type: 'string', default: path.join(SITE, 'build') } } });

const DOCS = '/docs/zrok';
// every page that renders an imported YAML file through cat-yaml.jsx, with the file it imports. The check finds a
// further page rendering one of these files by the file's first line, and fails until the page is added here. A new
// YAML file is not found that way, so a page that renders one has to be added by hand.
const YAML_EXAMPLES = [
    { route: `${DOCS}/how-tos/install/linux/`, source: 'docs/how-tos/install/_ansible_repo_setup.yaml' },
    { route: `${DOCS}/1.1/guides/install/linux/`, source: 'zrok_versioned_docs/version-1.1/guides/install/_ansible_repo_setup.yaml' },
    { route: `${DOCS}/1.1/guides/frontdoor/`, source: 'zrok_versioned_docs/version-1.1/guides/install/_ansible_repo_setup.yaml' },
    { route: `${DOCS}/1.0/guides/install/linux/`, source: 'zrok_versioned_docs/version-1.0/guides/install/_ansible_repo_setup.yaml' },
    { route: `${DOCS}/1.0/guides/frontdoor/`, source: 'zrok_versioned_docs/version-1.0/guides/install/_ansible_repo_setup.yaml' },
];

const walk = (dir) =>
    fs.readdirSync(dir, { withFileTypes: true }).flatMap((e) => (e.isDirectory() ? walk(path.join(dir, e.name)) : [path.join(dir, e.name)]));
const pages = walk(args.build).filter((f) => f.endsWith('.html'));
const route = (file) => '/' + path.relative(args.build, file).replace(/index\.html$/, '');
const attributes = (tag) => Object.fromEntries([...tag.matchAll(/\s([\w-]+)="([^"]*)"/g)].map(([, k, v]) => [k, v.replace(/&amp;/g, '&')]));
const ENTITIES = { '&quot;': '"', '&#x27;': "'", '&#39;': "'", '&lt;': '<', '&gt;': '>', '&amp;': '&' };
const pageText = (file) => fs.readFileSync(file, 'utf8').replace(/<[^>]+>/g, '').replace(/&(quot|#x27|#39|lt|gt|amp);/g, (e) => ENTITIES[e]);

// ---- images ----

// the images Docusaurus processed: emitted under /assets/images/, or inlined as data when small.
function generatedImages() {
    const images = new Map();
    const problems = [];
    for (const file of pages) {
        for (const [tag] of fs.readFileSync(file, 'utf8').matchAll(/<img\s[^>]*>/g)) {
            const { src, width, height } = attributes(tag);
            if (!src?.startsWith('/assets/images/') && !src?.startsWith('data:image/')) continue;
            const name = src.startsWith('data:') ? `${src.slice(0, 30)}...` : src;
            if (!width || !height) {
                problems.push(`${route(file)}: '${name}' has no width or height`);
                continue;
            }
            const key = `${src} ${width}x${height}`;
            if (!images.has(key)) images.set(key, { src, name, width: Number(width), height: Number(height), on: route(file) });
        }
    }
    return { images: [...images.values()], problems };
}

const DECODE = `(src) => new Promise((done) => {
    const i = new Image();
    i.onload = () => done([i.naturalWidth, i.naturalHeight]);
    i.onerror = () => done(null);
    i.src = src;
})`;

async function images(page) {
    const { images, problems } = generatedImages();
    await step(page, `every processed image has the size of its file (${images.length} images)`, async () => {
        if (!images.length) return ['no processed images found in the build'];
        await page.goto(`${DOCS}/intro/`);
        for (const { src, name, width, height, on } of images) {
            const got = await page.evaluate(`(${DECODE})(${JSON.stringify(src)})`);
            if (!got) problems.push(`${on}: '${name}' does not decode`);
            else if (got[0] !== width || got[1] !== height) problems.push(`${on}: '${name}' is ${got[0]}x${got[1]}, the page says ${width}x${height}`);
        }
        return problems;
    });
}

// ---- YAML examples ----

// what the source file says, as a list of 'key: value', 'key:' and '- item' entries in document order. Only block
// mappings and sequences of plain or quoted scalars and literal or folded block scalars are understood; any other line
// is reported, so a source that uses more of YAML makes the check fail instead of passing unread.
function expected(text) {
    const lines = text.split('\n');
    const items = [];
    const problems = [];
    const unquote = (v) => v.replace(/^'(.*)'$/, (_, s) => s.replace(/''/g, "'")).replace(/^"(.*)"$/, '$1');
    for (let n = 0; n < lines.length; n++) {
        const line = lines[n].replace(/\s+$/, '');
        if (!line.trim() || line.trim().startsWith('#')) continue;
        const [, indent, dashes, rest] = line.match(/^(\s*)((?:- +)*)(.*)$/);
        const pair = rest.match(/^([^\s'"#][^:#]*?):(?:\s+(.*))?$/);
        const prefix = dashes.replace(/ +/g, ' ');
        if (!pair) {
            if (!dashes || /^[|>[{&*!]/.test(rest)) problems.push(`unsupported line ${n + 1}: '${line.trim()}'`);
            else items.push(`${prefix}${unquote(rest)}`);
            continue;
        }
        const [, key, value = ''] = pair;
        if (/^[|>][+-]?\d*$/.test(value)) {
            const block = [];
            const depth = indent.length + dashes.length;
            while (n + 1 < lines.length && (!lines[n + 1].trim() || lines[n + 1].search(/\S/) > depth)) block.push(lines[++n].trim());
            items.push(`${prefix}${key}: ${block.join(' ').trim()}`);
        } else if (/^[[{&*!]/.test(value)) {
            problems.push(`unsupported value on line ${n + 1}: '${line.trim()}'`);
        } else {
            items.push(`${prefix}${key}:${value ? ' ' + unquote(value) : ''}`);
        }
    }
    return { items: items.map((i) => i.replace(/\s+/g, ' ')), problems };
}

// the rendered YAML with block scalar indicators and quotes removed, and runs of whitespace made single spaces.
const normalise = (text) =>
    text
        .replace(/:[ \t]*[|>][+-]?\d*[ \t]*\n/g, ': ')
        .replace(/(:|^\s*-) '((?:[^']|'')*)'(?=\s*$)/gm, (_, k, s) => `${k} ${s.replace(/''/g, "'")}`)
        .replace(/(:|^\s*-) "((?:[^"\\]|\\.)*)"(?=\s*$)/gm, '$1 $2')
        .replace(/\s+/g, ' ');

// the lines of the code block whose first line is the first line of the source, or null.
const BLOCK = (first) => `(() => {
    for (const pre of document.querySelectorAll('pre')) {
        const lines = [...pre.querySelectorAll('.token-line')].map((l) => l.textContent.replace(/\\n$/, ''));
        if (lines[0]?.trim() === ${JSON.stringify(first)}) return lines.join('\\n');
    }
    return null;
})()`;

// the install pages ask GitHub for the latest release's downloads (src/components/assets-context.jsx); every such
// request is answered with a release that has none.
async function fakeGitHub(page, browser) {
    browser.listeners.add(async ({ method, params, sessionId }) => {
        if (method !== 'Fetch.requestPaused' || sessionId !== page.sessionId) return;
        const headers = [{ name: 'Access-Control-Allow-Origin', value: page.origin }, { name: 'Content-Type', value: 'application/json' }];
        const body = Buffer.from(JSON.stringify({ assets: [] })).toString('base64');
        await browser.send('Fetch.fulfillRequest', { requestId: params.requestId, responseCode: 200, responseHeaders: headers, body }, sessionId).catch(() => {});
    });
    await page.send('Fetch.enable', { patterns: [{ urlPattern: '*://api.github.com/*' }] });
}

async function yamlExamples(page) {
    const firsts = new Set(YAML_EXAMPLES.map(({ source }) => fs.readFileSync(path.join(SITE, source), 'utf8').split('\n').find((l) => l.trim()).trim()));
    await step(page, `the pages rendering YAML examples are the ${YAML_EXAMPLES.length} listed`, () => {
        const found = pages.filter((f) => { const text = pageText(f); return [...firsts].some((first) => text.includes(first)); }).map(route);
        const listed = YAML_EXAMPLES.map((e) => e.route);
        return [
            ...found.filter((r) => !listed.includes(r)).map((r) => `'${r}' renders a YAML example and is not listed`),
            ...listed.filter((r) => !found.includes(r)).map((r) => `'${r}' does not render its YAML example`),
        ];
    });
    for (const { route: at, source } of YAML_EXAMPLES) {
        const text = fs.readFileSync(path.join(SITE, source), 'utf8');
        const first = text.split('\n').find((l) => l.trim()).trim();
        await step(page, `${at}: the YAML example matches '${source}' before and after hydration`, async () => {
            const problems = [];
            await page.send('Network.setBlockedURLs', { urls: ['*.js'] });
            await page.send('Page.navigate', { url: page.origin + at });
            await page.until(`location.pathname === ${JSON.stringify(at)} && document.readyState === 'complete'`, `'${at}' without scripts`);
            const server = await page.evaluate(BLOCK(first));
            page.problems.splice(0, Infinity, ...page.problems.filter((p) => !/ for \S+\.js$/.test(p)));
            await page.send('Network.setBlockedURLs', { urls: [] });
            await page.goto(at);
            const client = await page.evaluate(BLOCK(first));
            if (server === null) return [`no code block starting '${first}' in the server-rendered page`];
            if (client === null) return [`no code block starting '${first}' after hydration`];
            if (client !== server) {
                const [a, b] = [server.split('\n'), client.split('\n')];
                const at = a.findIndex((l, i) => l !== b[i]);
                problems.push(`the hydrated block differs from the server-rendered one at line ${at + 1}: '${a[at]}' became '${b[at]}'`);
            }
            const { items, problems: unread } = expected(text);
            problems.push(...unread.map((p) => `${source}: ${p}`));
            const rendered = normalise(client);
            let from = 0;
            for (const item of items) {
                const found = rendered.indexOf(item, from);
                if (found < 0) {
                    problems.push(`'${item}' is not rendered${from ? ` after '${rendered.slice(Math.max(0, from - 60), from).trim()}'` : ''}`);
                    break;
                }
                from = found + item.length;
            }
            return problems;
        });
    }
}

// ---- stylesheet images ----

const DRAW = `(src) => new Promise((done) => {
    const i = new Image();
    i.onload = () => {
        const c = document.createElement('canvas');
        c.width = c.height = 64;
        const g = c.getContext('2d');
        g.drawImage(i, 0, 0, 64, 64);
        const d = g.getImageData(0, 0, 64, 64).data;
        let n = 0;
        for (let p = 3; p < d.length; p += 4) if (d[p] > 0) n++;
        done(n);
    };
    i.onerror = () => done(-1);
    i.src = src;
})`;

async function stylesheetImages(page) {
    const sheets = walk(path.join(args.build, 'assets', 'css')).filter((f) => f.endsWith('.css'));
    const uris = new Set();
    for (const sheet of sheets)
        for (const [, a, b, c] of fs.readFileSync(sheet, 'utf8').matchAll(/url\((?:"(data:image\/svg\+xml[^"]*)"|'(data:image\/svg\+xml[^']*)'|(data:image\/svg\+xml[^)"']*))\)/g))
            uris.add(a ?? b ?? c);
    await step(page, `every SVG image in the stylesheets decodes and draws (${uris.size} images)`, async () => {
        if (!uris.size) return ['no SVG images found in the stylesheets'];
        await page.goto(`${DOCS}/intro/`);
        const problems = [];
        for (const uri of uris) {
            const painted = await page.evaluate(`(${DRAW})(${JSON.stringify(uri)})`);
            if (painted < 0) problems.push(`does not decode: ${uri.slice(0, 120)}...`);
            else if (painted === 0) problems.push(`draws nothing: ${uri.slice(0, 120)}...`);
        }
        return problems;
    });
}

// ---- licences ----

const LICENCE = '/licenses/js-yaml/LICENSE.txt';

async function licences(origin) {
    const problems = [];
    try {
        const pkg = createRequire(path.join(SITE, 'src', 'components', 'cat-yaml.jsx')).resolve('js-yaml/package.json');
        const upstream = fs.readFileSync(path.join(path.dirname(pkg), 'LICENSE'), 'utf8');
        const response = await fetch(origin + LICENCE);
        if (!response.ok) problems.push(`${LICENCE} answers ${response.status}`);
        else if ((await response.text()) !== upstream) problems.push(`${LICENCE} differs from ${path.join(path.dirname(pkg), 'LICENSE')}`);
    } catch (e) {
        problems.push(e.message);
    }
    report(`the licence of the bundled js-yaml is published with the site`, problems);
}

// ---- the check ----

const site = await serve(args.build);
const browser = await launch();
try {
    const page = await openPage(browser, site.origin);
    await page.viewport({ width: 1440, height: 1000 });
    await images(page);
    await fakeGitHub(page, browser);
    await yamlExamples(page);
    await stylesheetImages(page);
    await page.close();
    await licences(site.origin);
} catch (e) {
    report('the check ran to the end', [e.message]);
} finally {
    await browser.close();
    site.close();
}
console.log(failed() ? `${failed()} checks failed` : 'all checks passed');
process.exitCode = failed() ? 1 : 0;
