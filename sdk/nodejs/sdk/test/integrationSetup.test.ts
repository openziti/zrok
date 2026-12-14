// exercises the integration fixture (test/integration/setup.ts) against a local fake
// controller, so its file handling is checked on every run, not only when a real
// controller is configured.

import {describe, it, expect, beforeAll, afterAll, beforeEach, afterEach, vi} from "vitest";
import {isolatedHome} from "./isolatedHome";
import {isolatedRootDir, resetIsolatedRoot} from "./fixtures";
import * as fs from "node:fs";
import * as http from "node:http";
import {AddressInfo} from "node:net";
import * as path from "node:path";

// with --no-isolate a worker keeps both its module mocks and its module cache between
// test files. other files mock ../src/api, and enable.test.ts mocks the api enable.ts
// uses, so drop any such mock and load the fixture and the sdk modules it uses afresh.
vi.unmock("../src/api");
vi.resetModules();
const {cleanupRoot, createEnabledRoot} = await import("./integration/setup");
const {loadRoot} = await import("../src/zrok/environment");

type Request = {url: string; token: string | undefined; body: any};

const identityCfg = '{"ztAPI":"https://fake.invalid","id":{"key":"fake"}}';

describe.sequential("integration fixture", () => {
    let server: http.Server;
    let endpoint: string;
    let requests: Request[] = [];
    let failEnable = false;

    beforeAll(async () => {
        // the root's endpoint must be the fake controller, not one set for real integration runs
        vi.stubEnv("ZROK2_API_ENDPOINT", "");
        vi.stubEnv("ZROK_API_ENDPOINT", "");

        server = http.createServer((req, res) => {
            let chunks: Buffer[] = [];
            req.on("data", (c) => chunks.push(c));
            req.on("end", () => {
                let raw = Buffer.concat(chunks).toString();
                let token = req.headers["x-token"];
                requests.push({url: req.url!, token: Array.isArray(token) ? token[0] : token, body: raw ? JSON.parse(raw) : undefined});
                if (req.url === "/api/v2/clientVersionCheck" || req.url === "/api/v2/disable") {
                    res.writeHead(200).end();
                } else if (req.url === "/api/v2/enable" && !failEnable) {
                    res.writeHead(201, {"Content-Type": "application/json"}).end(JSON.stringify({identity: "zid-fake", cfg: identityCfg}));
                } else {
                    res.writeHead(500).end();
                }
            });
        });
        await new Promise<void>((resolve) => server.listen(0, "127.0.0.1", resolve));
        endpoint = "http://127.0.0.1:" + (server.address() as AddressInfo).port;
    });

    afterAll(async () => {
        vi.unstubAllEnvs();
        await new Promise((resolve) => server.close(resolve));
    });

    beforeEach(() => {
        resetIsolatedRoot();
        requests = [];
        failEnable = false;
    });

    afterEach(() => resetIsolatedRoot());

    const file = (...parts: string[]): string => path.join(isolatedRootDir(), ...parts);

    it("should enable into the disposable home and read back", async () => {
        let root = await createEnabledRoot(endpoint, "account-token");

        expect(root.metadata.rootPath).toBe(isolatedRootDir());
        expect(JSON.parse(fs.readFileSync(file("metadata.json"), "utf8"))).toEqual({v: "v0.4"});
        expect(JSON.parse(fs.readFileSync(file("environment.json"), "utf8"))).toEqual({
            zrok_token: "account-token",
            ziti_identity: "zid-fake",
            api_endpoint: endpoint,
        });
        expect(fs.readFileSync(file("identities", "environment.json"), "utf8")).toBe(identityCfg);
        expect(requests.map((r) => r.url)).toEqual(["/api/v2/clientVersionCheck", "/api/v2/enable"]);
        expect(requests.find((r) => r.url === "/api/v2/enable")?.token).toBe("account-token");

        let loaded = loadRoot();
        expect(loaded.environment).toEqual(root.environment);

        await cleanupRoot(root);
    });

    it("should disable and remove only the files it wrote", async () => {
        let outside = path.join(isolatedHome(), "outside.txt");
        fs.writeFileSync(outside, "not the fixture's");

        let root = await createEnabledRoot(endpoint, "account-token");
        fs.writeFileSync(file("identities", "other.json"), "another identity");

        await cleanupRoot(root);

        expect(requests.find((r) => r.url === "/api/v2/disable")?.body).toEqual({identity: "zid-fake"});
        expect(fs.existsSync(file("metadata.json"))).toBe(false);
        expect(fs.existsSync(file("environment.json"))).toBe(false);
        expect(fs.existsSync(file("identities", "environment.json"))).toBe(false);
        expect(fs.readFileSync(file("identities", "other.json"), "utf8")).toBe("another identity");
        expect(fs.readFileSync(outside, "utf8")).toBe("not the fixture's");

        fs.rmSync(outside);
    });

    it("should remove the root directory when nothing else is in it", async () => {
        let root = await createEnabledRoot(endpoint, "account-token");
        await cleanupRoot(root);
        expect(fs.existsSync(isolatedRootDir())).toBe(false);
        expect(fs.existsSync(isolatedHome())).toBe(true);
    });

    it("should refuse a second root in the same home while the first is live", async () => {
        let results = await Promise.allSettled([
            createEnabledRoot(endpoint, "first-token"),
            createEnabledRoot(endpoint, "second-token"),
        ]);

        let fulfilled = results.filter((r) => r.status === "fulfilled");
        let rejected = results.filter((r) => r.status === "rejected");
        expect(fulfilled).toHaveLength(1);
        expect(rejected).toHaveLength(1);
        expect((rejected[0] as PromiseRejectedResult).reason.code).toBe("EEXIST");

        let root = (fulfilled[0] as PromiseFulfilledResult<any>).value;
        expect(requests.filter((r) => r.url === "/api/v2/enable")).toHaveLength(1);
        expect(JSON.parse(fs.readFileSync(file("environment.json"), "utf8")).zrok_token).toBe(root.environment.accountToken);

        await cleanupRoot(root);
        expect(fs.existsSync(isolatedRootDir())).toBe(false);
    });

    it("should release its claim when enable fails", async () => {
        failEnable = true;
        await expect(createEnabledRoot(endpoint, "account-token")).rejects.toThrow("unable to enable environment");
        expect(fs.existsSync(isolatedRootDir())).toBe(false);
    });
});
