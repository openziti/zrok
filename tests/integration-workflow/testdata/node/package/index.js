// stands in for the packed Node SDK in the workflow regression tests: the part of its public API that the packed
// consumer (tests/node-sdk-scenario/consumer.mjs) uses. the fake npm writes fake.json beside it on install: the state
// directory where it records each call in sdk.log, the mode that selects a failure, and the loopback port where
// express(share).listen() serves as the share's frontend would, answering only requests for the share's endpoint.
// the account token is recorded as a digest.

import {createHash} from "node:crypto";
import * as fs from "node:fs";
import * as http from "node:http";
import * as path from "node:path";

const cfg = JSON.parse(fs.readFileSync(new URL("./fake.json", import.meta.url), "utf8"));
const record = (line) => fs.appendFileSync(path.join(cfg.state, "sdk.log"), line + "\n");
const digest = (s) => createHash("sha256").update(s).digest("hex");
const never = () => new Promise(() => {});

export const PUBLIC_SHARE_MODE = "public";
export const PROXY_BACKEND_MODE = "proxy";

export class ShareRequest {
    constructor(shareMode, backendMode, target) {
        this.shareMode = shareMode;
        this.backendMode = backendMode;
        this.target = target;
        this.nameSelections = shareMode === PUBLIC_SHARE_MODE ? [{namespaceToken: "public"}] : undefined;
    }
}

const rootDir = () => path.join(process.env.HOME, ".zrok2");
const environmentFile = () => path.join(rootDir(), "environment.json");

export const loadRoot = () => {
    if (!fs.existsSync(path.join(rootDir(), "metadata.json"))) {
        throw new Error("no metadata in '" + rootDir() + "'");
    }
    return {isEnabled: () => fs.existsSync(environmentFile())};
};

export const enable = async (root, token, description, host) => {
    record(`enable token_sha256=${digest(token)} admin=${process.env.ZROK2_ADMIN_TOKEN === undefined ? "unset" : "set"}` +
        ` endpoint=${process.env.ZROK2_API_ENDPOINT} home=${process.env.HOME}`);
    fs.writeFileSync(environmentFile(), JSON.stringify({zrok_token: token}));
};

export const setLogLevel = (level) => record(`setLogLevel ${level}`);

export const init = async (root) => {
    if (cfg.mode === "leak-token") {
        console.log("ziti: unable to load the identity of " + JSON.parse(fs.readFileSync(environmentFile(), "utf8")).zrok_token);
    }
    if (cfg.mode === "init-fails" || cfg.mode === "leak-token") {
        throw new Error("simulated native binding failure");
    }
    record("init");
};

const shareToken = "shrnodefake";
const endpoint = shareToken + ".zrok.example";

export const createShare = async (root, req) => {
    record(`createShare ${req.shareMode} ${req.backendMode} ${(req.nameSelections || []).map((n) => n.namespaceToken).join(",")}`);
    const endpoints = {"no-endpoint": [], "malformed-endpoint": ["http://" + endpoint + "/"]}[cfg.mode] || [endpoint];
    return {shareToken, frontendEndpoints: endpoints};
};

export const express = (shr) => {
    const routes = new Map();
    return {
        get: (route, handler) => routes.set(route, handler),
        listen: (port, cb) => {
            record("listen");
            if (cfg.mode !== "unreachable") {
                http.createServer((req, res) => {
                    const handler = routes.get(req.url);
                    if (req.headers.host !== `${endpoint}:${cfg.port}` || !handler) {
                        res.writeHead(404).end("no such share");
                        return;
                    }
                    res.type = (t) => {
                        res.setHeader("Content-Type", t);
                        return res;
                    };
                    res.send = (body) => {
                        if (cfg.mode === "short-body") {
                            // declares a byte more than it delivers, then closes, as a connection cut short does
                            res.writeHead(200, {"Content-Length": String(Buffer.byteLength(body) + 1)});
                            res.write(body, () => res.socket.end());
                            return;
                        }
                        res.end(cfg.mode === "wrong-response" ? "another response" : body);
                    };
                    handler(req, res);
                }).listen(cfg.port, "127.0.0.1", () => cb());
            } else {
                // the real listener keeps the process alive whether or not the share is reachable
                setInterval(() => {}, 1000);
                cb();
            }
        },
    };
};

export const deleteShare = async (root, shr) => {
    record(`deleteShare ${shr.shareToken}`);
    if (cfg.mode === "release-fails") {
        throw new Error("simulated unshare failure");
    }
    if (cfg.mode === "release-hangs") {
        return never();
    }
};

export const listShares = async (root) => {
    record("listShares");
    return cfg.mode === "still-listed" ? [{token: shareToken}] : [];
};

export const disable = async (root) => {
    record("disable");
    fs.rmSync(environmentFile());
};
