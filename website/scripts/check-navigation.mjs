// browser check for keyboard navigation and the search widget in the production site build.
//
//   yarn build && yarn check:navigation
//
// Serves ./build on the loopback interface and opens it in headless Chromium at a desktop and a narrow size.
//
// Keyboard focus is checked twice: with the page's scripts blocked, which is what a visitor sees before hydration or
// without JavaScript, and after hydration. Tab has to show a focus ring, including after a click elsewhere in the
// page, and a pointer click must not. The NetFoundry theme hides focus rings until its script sees a Tab, so the
// first case depends on the rule for it in src/css/custom.css.
//
// The search widget is opened, queried and closed with every Algolia request answered by a local fixture. Every
// other host is unresolvable, so the result does not depend on the network and nothing reaches Algolia. The widget
// keeps its query in the page's address, so the check also follows a query into the address and back out of one.
// Set CHROMIUM to the browser binary if it is not found on the PATH.
//
//   --build DIR          check another build directory

import path from 'node:path';
import { parseArgs } from 'node:util';

import { VIEWPORTS, failed, launch, openPage, serve, step } from './browser.mjs';

const SITE = path.resolve(import.meta.dirname, '..');
const { values: args } = parseArgs({ options: { build: { type: 'string', default: path.join(SITE, 'build') } } });

// a docs page with a sidebar, a heading and links to other pages in its text.
const PAGE = '/docs/zrok/intro/';
// the Algolia application and index in docusaurus.config.ts.
const ALGOLIA = { appId: 'CO73R59OLO', indexName: 'zrok' };
const QUERY = 'zrokfixture';
// a query with characters that the search widget's address has to encode.
const ROUTED = 'zrokfixture & [1] = 50%';
const FIXTURE = { title: 'Local search fixture', url: '/docs/zrok/get-started/' };

// ---- input ----

const pause = (ms) => new Promise((r) => setTimeout(r, ms));

async function press(page, key, code, keyCode, modifiers = 0) {
    for (const type of ['rawKeyDown', 'keyUp'])
        await page.send('Input.dispatchKeyEvent', { type, key, code, modifiers, windowsVirtualKeyCode: keyCode, nativeVirtualKeyCode: keyCode });
    await pause(150);
}

const tab = (page) => press(page, 'Tab', 'Tab', 9);

async function click(page, [x, y]) {
    for (const type of ['mouseMoved', 'mousePressed', 'mouseReleased'])
        await page.send('Input.dispatchMouseEvent', { type, x, y, button: 'left', clickCount: 1 });
    await pause(150);
}

// the centre of the first visible element matching the selector, inside the viewport.
const point = (page, selector) =>
    page.evaluate(`(() => {
        for (const e of document.querySelectorAll(${JSON.stringify(selector)})) {
            e.scrollIntoView({ block: 'center' });
            const r = e.getBoundingClientRect();
            if (r.width > 0 && r.height > 0 && getComputedStyle(e).visibility !== 'hidden') return [r.x + Math.min(r.width / 2, 20), r.y + r.height / 2];
        }
        return null;
    })()`);

// ---- keyboard focus ----

// what has focus, and whether it is drawn with an outline.
const FOCUS = `(() => {
    const a = document.activeElement, s = getComputedStyle(a);
    return {
        body: a === document.body,
        what: (a.tagName + ' ' + (a.getAttribute('aria-label') || a.innerText || '').trim().split('\\n')[0]).slice(0, 60),
        ring: s.outlineStyle !== 'none' && parseFloat(s.outlineWidth) > 0,
        outline: s.outline,
    };
})()`;

async function focused(page, { ring, what }) {
    const got = await page.evaluate(FOCUS);
    if (got.body) return [`nothing has focus, ${what} was expected`];
    if (got.ring !== ring) return [`'${got.what}' has ${ring ? 'no focus ring' : 'a focus ring'}, outline '${got.outline}'`];
    return [];
}

async function load(page, route, hydrate) {
    if (hydrate) return page.goto(route);
    await page.send('Page.navigate', { url: page.origin + route });
    await page.until(`location.pathname === ${JSON.stringify(route)} && document.readyState === 'complete' && !!document.querySelector('main h1')`, `'${route}'`);
}

async function keyboard(page, size, hydrate) {
    const phase = hydrate ? 'after hydration' : 'without scripts';
    const name = (what) => `keyboard ${size} ${phase}: ${what}`;
    // blocked scripts are reported as failed requests for a .js file; they are the point of this phase.
    const blocked = (problems) => problems.splice(0, Infinity, ...problems.filter((p) => !/ for \S+\.js$/.test(p)));
    const run = async (what, body) =>
        step(page, name(what), async () => {
            const problems = await body();
            if (!hydrate) blocked(page.problems);
            return problems;
        });

    await page.send('Network.setBlockedURLs', { urls: hydrate ? [] : ['*.js'] });
    await run('the page loads with nothing focused', async () => {
        await load(page, PAGE, hydrate);
        const hydrated = await page.evaluate(`document.documentElement.dataset.hasHydrated === 'true'`);
        if (hydrated !== hydrate) return [`the page ${hydrated ? 'hydrated' : 'did not hydrate'}`];
        return (await page.evaluate(FOCUS)).body ? [] : ['something has focus on load'];
    });
    await run('Tab reaches the skip link with a focus ring', async () => {
        await tab(page);
        const skip = await page.evaluate(`document.activeElement.matches('a[href="#__docusaurus_skipToContent_fallback"]')`);
        return [...(skip ? [] : ['the first Tab did not reach the skip link']), ...(await focused(page, { ring: true, what: 'the skip link' }))];
    });
    await run('the next Tab moves on with a focus ring', async () => {
        await tab(page);
        const skip = await page.evaluate(`document.activeElement.matches('a[href="#__docusaurus_skipToContent_fallback"]')`);
        if (skip) return ['the second Tab stayed on the skip link'];
        return focused(page, { ring: true, what: 'the next control' });
    });
    await run('Tab after a click in the text continues from there with a focus ring', async () => {
        const at = await point(page, 'main h1');
        if (!at) return ['no heading to click'];
        await click(page, at);
        await tab(page);
        const after = await page.evaluate(`!!(document.querySelector('main h1').compareDocumentPosition(document.activeElement) & Node.DOCUMENT_POSITION_FOLLOWING)`);
        return [...(after ? [] : ['focus did not continue after the clicked heading']), ...(await focused(page, { ring: true, what: 'a control after the heading' }))];
    });
    await run('a click on a button leaves no focus ring', async () => {
        const at = await point(page, 'aside button.menu__caret, button.navbar__toggle');
        if (!at) return ['no button to click'];
        await click(page, at);
        const got = await page.evaluate(FOCUS);
        return got.ring ? [`'${got.what}' has a focus ring after a click, outline '${got.outline}'`] : [];
    });
    if (!hydrate) return page.send('Network.setBlockedURLs', { urls: [] });

    await run('a click on a link navigates without a focus ring', async () => {
        await page.goto(PAGE);
        await page.evaluate('window.sameDocument = true');
        const at = await point(page, `main article a[href^="/docs/zrok/"]:not([href^="${PAGE}"]):not(.hash-link)`);
        if (!at) return ['no link to click'];
        await click(page, at);
        await page.until(`location.pathname !== ${JSON.stringify(PAGE)} && document.documentElement.dataset.hasHydrated === 'true'`, 'the next page');
        const problems = (await page.evaluate('window.sameDocument === true')) ? [] : ['the browser loaded a new document'];
        const got = await page.evaluate(FOCUS);
        return got.ring ? [...problems, `'${got.what}' has a focus ring after a click, outline '${got.outline}'`] : problems;
    });
}

// ---- search ----

// answers every Algolia request on the page with one fixture hit, and records what was asked.
async function fakeAlgolia(page, browser) {
    const seen = [];
    const hit = {
        objectID: 'fixture-1', url: FIXTURE.url, url_without_anchor: FIXTURE.url, title: FIXTURE.title,
        hierarchy: { lvl0: 'zrok', lvl1: FIXTURE.title }, content: 'A result served by the local search fixture.',
    };
    const listen = async ({ method, params, sessionId }) => {
        if (method !== 'Fetch.requestPaused' || sessionId !== page.sessionId) return;
        const { request, requestId } = params;
        let body = '';
        if (request.method !== 'OPTIONS') {
            seen.push({ url: request.url, body: request.postData ?? '' });
            const query = (() => { try { return JSON.parse(request.postData).requests?.[0] ?? {}; } catch { return {}; } })();
            const result = { hits: [hit], nbHits: 1, page: 0, nbPages: 1, hitsPerPage: 20, processingTimeMS: 1, exhaustiveNbHits: true, query: QUERY, params: '', index: query.indexName };
            body = Buffer.from(JSON.stringify({ results: [result] })).toString('base64');
        }
        const headers = { 'Access-Control-Allow-Origin': page.origin, 'Access-Control-Allow-Headers': '*', 'Access-Control-Allow-Methods': 'GET, POST, OPTIONS', 'Content-Type': 'application/json' };
        await browser
            .send('Fetch.fulfillRequest', { requestId, responseCode: 200, responseHeaders: Object.entries(headers).map(([name, value]) => ({ name, value })), body }, sessionId)
            .catch(() => {});
    };
    browser.listeners.add(listen);
    await page.send('Fetch.enable', { patterns: ['*.algolia.net/*', '*.algolianet.com/*', '*.algolia.io/*'].map((urlPattern) => ({ urlPattern: `*://${urlPattern}` })) });
    return seen;
}

const INPUT = `document.querySelector('input[type=search]')`;

async function search(page, browser, size) {
    const name = (what) => `search ${size}: ${what}`;
    const seen = await fakeAlgolia(page, browser);
    await page.goto(PAGE);

    await step(page, name('the search button opens the search'), async () => {
        const at = await point(page, 'button.DocSearch-Button');
        if (!at) return ['no search button'];
        await click(page, at);
        await page.until(`document.activeElement === ${INPUT}`, 'the search box to take focus', 5000);
        return [];
    });
    await step(page, name('a query shows the fixture result'), async () => {
        await page.send('Input.insertText', { text: QUERY });
        const link = `[...document.querySelectorAll('a')].find((a) => a.textContent.trim() === ${JSON.stringify(FIXTURE.title)})`;
        await page.until(`!!${link}`, 'the fixture result', 5000);
        const problems = [];
        const href = await page.evaluate(`${link}.pathname`);
        if (href !== FIXTURE.url) problems.push(`the result links to '${href}'`);
        const asked = seen.filter((s) => s.body.includes(QUERY));
        if (!asked.length) problems.push(`no search request carried the query, ${seen.length} requests`);
        for (const { url, body } of asked) {
            if (!new URL(url).hostname.startsWith(ALGOLIA.appId.toLowerCase())) problems.push(`a search went to '${new URL(url).hostname}'`);
            if (!body.includes(`"indexName":"${ALGOLIA.indexName}"`)) problems.push(`a search did not name the '${ALGOLIA.indexName}' index`);
        }
        return problems;
    });
    await step(page, name('the query is written to the address'), async () => {
        await page.until(`location.search === ${JSON.stringify(`?query=${QUERY}`)}`, `'?query=${QUERY}' in the address`, 3000);
        return [];
    });
    await step(page, name('Escape closes the search and clears the address'), async () => {
        await press(page, 'Escape', 'Escape', 27);
        await page.until(`!${INPUT} && document.body.style.overflow === ''`, 'the search to close', 3000);
        await page.until(`location.search === ''`, 'the query to leave the address', 3000);
        return [];
    });
    if (size !== 'desktop') return;
    // the widget's router reads and writes the address with qs, which has to encode and decode the query exactly.
    await step(page, name('an address with a query opens the search with it, and typing updates the address'), async () => {
        const encoded = (q) => `?query=${encodeURIComponent(q)}`;
        await page.send('Page.navigate', { url: page.origin + PAGE + encoded(ROUTED) });
        await page.until(`location.pathname === ${JSON.stringify(PAGE)} && document.documentElement.dataset.hasHydrated === 'true'`, 'the page');
        const at = await point(page, 'button.DocSearch-Button');
        if (!at) return ['no search button'];
        await click(page, at);
        await page.until(`${INPUT}?.value === ${JSON.stringify(ROUTED)}`, `the search box to hold '${ROUTED}'`, 5000);
        await page.send('Input.insertText', { text: '1' });
        await page.until(`location.search === ${JSON.stringify(encoded(ROUTED + '1'))}`, `'${encoded(ROUTED + '1')}' in the address`, 3000);
        await press(page, 'Escape', 'Escape', 27);
        await page.until(`!${INPUT}`, 'the search to close', 3000);
        return [];
    });
    await step(page, name('Ctrl+K opens the search and Escape closes it'), async () => {
        await press(page, 'k', 'KeyK', 75, 2);
        await page.until(`document.activeElement === ${INPUT}`, 'the search box to take focus', 5000);
        await press(page, 'Escape', 'Escape', 27);
        await page.until(`!${INPUT}`, 'the search to close', 3000);
        return [];
    });
}

// ---- the check ----

const site = await serve(args.build);
const browser = await launch();
try {
    for (const [size, viewport] of Object.entries(VIEWPORTS)) {
        for (const hydrate of [false, true]) {
            const page = await openPage(browser, site.origin);
            await page.viewport(viewport);
            await keyboard(page, size, hydrate);
            await page.close();
        }
        const page = await openPage(browser, site.origin);
        await page.viewport(viewport);
        await search(page, browser, size);
        await page.close();
    }
} finally {
    await browser.close();
    site.close();
}
console.log(failed() ? `${failed()} checks failed` : 'all checks passed');
process.exitCode = failed() ? 1 : 0;
