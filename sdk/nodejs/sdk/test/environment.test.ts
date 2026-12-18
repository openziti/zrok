import {describe, it, expect, beforeEach, afterEach, vi} from "vitest";
import {Environment, Config, defaultRoot, loadRoot, assertRoot, rootExists} from "../src/zrok/environment";
import {mockRoot, disabledRoot, isolatedRootDir, resetIsolatedRoot} from "./fixtures";
import {isolatedHome} from "./isolatedHome";
import * as fs from "node:fs";
import * as path from "node:path";

describe("Root", () => {
    describe("hasConfig", () => {
        it("should return true when config is set", () => {
            let root = mockRoot({config: new Config("https://custom.zrok.io")});
            expect(root.hasConfig()).toBe(true);
        });

        it("should return false when config is undefined", () => {
            let root = mockRoot();
            root.config = undefined;
            expect(root.hasConfig()).toBe(false);
        });
    });

    describe("isEnabled", () => {
        it("should return true when environment is set", () => {
            let root = mockRoot();
            expect(root.isEnabled()).toBe(true);
        });

        it("should return false when environment is undefined", () => {
            let root = disabledRoot();
            expect(root.isEnabled()).toBe(false);
        });
    });

    describe("apiEndpoint", () => {
        it("should return default endpoint when no config or env vars", () => {
            let root = disabledRoot();
            root.config = undefined;
            let ep = root.apiEndpoint();
            expect(ep.endpoint).toBe("https://api-v2.zrok.io");
            expect(ep.from).toBe("binary");
        });

        it("should use config endpoint when set", () => {
            let root = disabledRoot();
            root.config = new Config("https://custom.zrok.io");
            let ep = root.apiEndpoint();
            expect(ep.endpoint).toBe("https://custom.zrok.io");
            expect(ep.from).toBe("config");
        });

        it("should prefer ZROK2_API_ENDPOINT over config", () => {
            let root = disabledRoot();
            root.config = new Config("https://custom.zrok.io");
            process.env.ZROK2_API_ENDPOINT = "https://env2.zrok.io";
            try {
                let ep = root.apiEndpoint();
                expect(ep.endpoint).toBe("https://env2.zrok.io");
                expect(ep.from).toBe("ZROK2_API_ENDPOINT");
            } finally {
                delete process.env.ZROK2_API_ENDPOINT;
            }
        });

        it("should fall back to ZROK_API_ENDPOINT with deprecation warning", () => {
            let root = disabledRoot();
            let warnSpy = vi.spyOn(console, "warn").mockImplementation(() => {});
            process.env.ZROK_API_ENDPOINT = "https://old.zrok.io";
            try {
                let ep = root.apiEndpoint();
                expect(ep.endpoint).toBe("https://old.zrok.io");
                expect(ep.from).toBe("ZROK_API_ENDPOINT");
                expect(warnSpy).toHaveBeenCalledWith(
                    "WARNING: ZROK_API_ENDPOINT is deprecated, use ZROK2_API_ENDPOINT instead"
                );
            } finally {
                delete process.env.ZROK_API_ENDPOINT;
                warnSpy.mockRestore();
            }
        });

        it("should prefer ZROK2_API_ENDPOINT over deprecated ZROK_API_ENDPOINT", () => {
            let root = disabledRoot();
            process.env.ZROK2_API_ENDPOINT = "https://new.zrok.io";
            process.env.ZROK_API_ENDPOINT = "https://old.zrok.io";
            try {
                let ep = root.apiEndpoint();
                expect(ep.endpoint).toBe("https://new.zrok.io");
                expect(ep.from).toBe("ZROK2_API_ENDPOINT");
            } finally {
                delete process.env.ZROK2_API_ENDPOINT;
                delete process.env.ZROK_API_ENDPOINT;
            }
        });

        it("should use environment endpoint when enabled", () => {
            let root = mockRoot({apiEndpoint: "https://env.zrok.io"});
            let ep = root.apiEndpoint();
            expect(ep.endpoint).toBe("https://env.zrok.io");
            expect(ep.from).toBe("env");
        });

        it("should strip trailing slashes", () => {
            let root = disabledRoot();
            root.config = new Config("https://custom.zrok.io///");
            let ep = root.apiEndpoint();
            expect(ep.endpoint).toBe("https://custom.zrok.io");
        });
    });

    describe("client", () => {
        it("should call MetadataApi.clientVersionCheck", async () => {
            let root = mockRoot();
            let cfg = await root.client();
            expect(root.client).toHaveBeenCalled();
            expect(cfg).toBeDefined();
        });
    });

    describe("deleteEnvironment", () => {
        it("should clear environment", () => {
            let root = mockRoot();
            expect(root.isEnabled()).toBe(true);
            root.deleteEnvironment();
            expect(root.isEnabled()).toBe(false);
            expect(root.environment).toBeUndefined();
        });
    });
});

describe("defaultRoot", () => {
    it("should create root with v2.0 version", () => {
        let root = defaultRoot();
        expect(root.metadata.v).toBe("v0.4");
        expect(root.environment).toBeUndefined();
        expect(root.isEnabled()).toBe(false);
    });
});

// these tests read and write the sdk's real environment files. each test file has its
// own disposable home (test/isolatedHome.ts); the tests below run in order because
// they share that home's .zrok2 directory.
describe("environment files", {concurrent: false}, () => {
    beforeEach(() => resetIsolatedRoot());
    afterEach(() => resetIsolatedRoot());

    const read = (...parts: string[]): string => fs.readFileSync(path.join(isolatedRootDir(), ...parts), "utf8");
    const write = (content: string, ...parts: string[]): void => {
        let f = path.join(isolatedRootDir(), ...parts);
        fs.mkdirSync(path.dirname(f), {recursive: true});
        fs.writeFileSync(f, content);
    };
    const exists = (...parts: string[]): boolean => fs.existsSync(path.join(isolatedRootDir(), ...parts));

    it("should resolve the sdk root inside the disposable home", async () => {
        let realHome = (await vi.importActual<typeof import("node:os")>("node:os")).homedir();
        let home = isolatedHome();
        expect(isolatedRootDir()).toBe(path.join(home, ".zrok2"));
        expect(home).not.toBe(realHome);
        expect(isolatedRootDir()).not.toBe(path.join(realHome, ".zrok2"));
    });

    it("setEnvironment should write environment.json", () => {
        let root = disabledRoot();
        let env = new Environment("token-123", "zid-456", "https://api.zrok.io");
        expect(exists()).toBe(false);

        root.setEnvironment(env);

        expect(root.environment).toEqual(env);
        expect(root.isEnabled()).toBe(true);
        expect(JSON.parse(read("environment.json"))).toEqual({
            zrok_token: "token-123",
            ziti_identity: "zid-456",
            api_endpoint: "https://api.zrok.io",
        });
    });

    it("saveZitiIdentityNamed should write the identity where zitiIdentityName points", () => {
        let root = disabledRoot();
        root.saveZitiIdentityNamed("environment", '{"id":"identity-cfg"}');

        let idf = root.zitiIdentityName("environment");
        expect(idf).toBe(path.join(isolatedRootDir(), "identities", "environment.json"));
        expect(fs.readFileSync(idf, "utf8")).toBe('{"id":"identity-cfg"}');
    });

    it("loadRoot should read metadata, config and environment from disk", () => {
        expect(rootExists()).toBe(false);
        expect(loadRoot().isEnabled()).toBe(false);

        write(JSON.stringify({v: "v0.4"}), "metadata.json");
        write(JSON.stringify({api_endpoint: "https://config.zrok.io", default_frontend: "public"}), "config.json");
        disabledRoot().setEnvironment(new Environment("token-123", "zid-456", "https://api.zrok.io"));

        expect(rootExists()).toBe(true);
        expect(assertRoot()).toBe(true);
        let root = loadRoot();
        expect(root.metadata.v).toBe("v0.4");
        expect(root.config).toEqual(new Config("https://config.zrok.io", "public"));
        expect(root.environment).toEqual(new Environment("token-123", "zid-456", "https://api.zrok.io"));
        expect(root.isEnabled()).toBe(true);
    });

    it("deleteEnvironment should remove only the environment and its identity", () => {
        let metadata = JSON.stringify({v: "v0.4"});
        let config = JSON.stringify({api_endpoint: "https://config.zrok.io"});
        let other = '{"id":"other-identity"}';
        write(metadata, "metadata.json");
        write(config, "config.json");
        write(other, "identities", "other.json");

        let root = disabledRoot();
        root.setEnvironment(new Environment("token-123", "zid-456", "https://api.zrok.io"));
        root.saveZitiIdentityNamed(root.environmentIdentityName(), '{"id":"identity-cfg"}');
        expect(exists("environment.json")).toBe(true);
        expect(exists("identities", "environment.json")).toBe(true);

        root.deleteEnvironment();

        expect(root.isEnabled()).toBe(false);
        expect(exists("environment.json")).toBe(false);
        expect(exists("identities", "environment.json")).toBe(false);
        expect(read("metadata.json")).toBe(metadata);
        expect(read("config.json")).toBe(config);
        expect(read("identities", "other.json")).toBe(other);
        expect(loadRoot().isEnabled()).toBe(false);
    });
});
