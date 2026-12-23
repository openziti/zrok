import {afterEach, describe, expect, it, vi} from "vitest";
import * as http from "node:http";
import * as zlib from "node:zlib";
import Express from "express";
// @ts-ignore
import ziti from "@openziti/ziti-sdk-nodejs";
import {express, Share} from "../src";

// express(share).listen() hands its callbacks to the native ziti_listen, and every
// response leaves through the native ziti_write. replacing those two functions lets
// a request travel the adapter's real path (the OpenZiti listener, its ZitiSocket,
// node's http parser and the express app) without a controller or a network.

// listen() re-parents node's http.Server onto the OpenZiti listener for the whole
// process. it is put back after each test, so that a later http server in the same
// worker (the test fixture's, or one under --no-isolate) still listens on a port.
const serverPrototype = Object.getPrototypeOf(http.Server.prototype);
const serverConstructorPrototype = Object.getPrototypeOf(http.Server);

afterEach(() => {
    Object.setPrototypeOf(http.Server.prototype, serverPrototype);
    Object.setPrototypeOf(http.Server, serverConstructorPrototype);
    vi.restoreAllMocks();
});

type Response = {status: number; headers: Record<string, string>; body: string};

// parses one complete response with a Content-Length, or returns undefined while
// bytes are still missing.
const parseResponse = (raw: Buffer): Response | undefined => {
    const end = raw.indexOf("\r\n\r\n");
    if (end < 0) {
        return undefined;
    }
    const [statusLine, ...headerLines] = raw.subarray(0, end).toString("latin1").split("\r\n");
    const headers: Record<string, string> = {};
    for (const line of headerLines) {
        const colon = line.indexOf(":");
        headers[line.slice(0, colon).trim().toLowerCase()] = line.slice(colon + 1).trim();
    }
    const length = Number(headers["content-length"]);
    if (!Number.isInteger(length)) {
        throw new Error("response without a Content-Length: '" + statusLine + "'");
    }
    const body = raw.subarray(end + 4);
    if (body.length < length) {
        return undefined;
    }
    return {status: Number(statusLine.split(" ")[1]), headers, body: body.subarray(0, length).toString("utf8")};
}

// starts the app the way an sdk user does and returns the service it listens on and
// a function that sends one request over a new OpenZiti client connection.
const serve = (app: Express.Application) => {
    const listen = vi.spyOn(ziti, "ziti_listen").mockImplementation(() => {});
    const written = new Map<number, Buffer[]>();
    vi.spyOn(ziti, "ziti_write").mockImplementation((client: number, buf: Buffer, cb?: (status: number) => void) => {
        written.set(client, [...(written.get(client) ?? []), Buffer.from(buf)]);
        cb?.(0);
    });
    app.listen(undefined, () => {});
    expect(listen).toHaveBeenCalledTimes(1);
    const [service, index, , , onConnect, onData] = listen.mock.calls[0] as any[];

    // a request arrives in one or more chunks, as the OpenZiti connection delivers
    // them; later chunks follow once the earlier ones have been handled.
    let nextClient = 1000;
    const request = async (...chunks: (Buffer | string)[]): Promise<Response> => {
        const client = nextClient++;
        onConnect({js_arb_data: index, client});
        for (const [i, chunk] of chunks.entries()) {
            if (i > 0) {
                await new Promise((resolve) => setTimeout(resolve, 20));
            }
            onData({js_arb_data: index, app_data: Buffer.from(chunk)});
        }
        let response: Response | undefined;
        await vi.waitFor(() => {
            response = parseResponse(Buffer.concat(written.get(client) ?? []));
            expect(response).toBeDefined();
        });
        return response!;
    }
    return {service, request};
}

const get = (path: string, headers: Record<string, string> = {}): string =>
    "GET " + path + " HTTP/1.1\r\nHost: test-share\r\nConnection: close\r\n" +
    Object.entries(headers).map(([k, v]) => k + ": " + v + "\r\n").join("") + "\r\n";

const post = (path: string, contentType: string, body: Buffer, headers: Record<string, string> = {}): Buffer =>
    Buffer.concat([
        Buffer.from("POST " + path + " HTTP/1.1\r\nHost: test-share\r\nConnection: close\r\n" +
            "Content-Type: " + contentType + "\r\nContent-Length: " + body.length + "\r\n" +
            Object.entries(headers).map(([k, v]) => k + ": " + v + "\r\n").join("") + "\r\n"),
        body,
    ]);

// not concurrent: the tests spy on the same native functions, and listen() changes node's
// http prototypes for the whole process until afterEach puts them back.
describe("express adapter", {concurrent: false}, () => {
    it("listens on the share token and answers a routed request with its parameters and query", async () => {
        const app = express(new Share("express-share-token", undefined));
        app.get("/items/:id", (req, res) => {
            res.json({id: req.params.id, query: req.query});
        });
        const {service, request} = serve(app);
        expect(service).toBe("express-share-token");

        const res = await request(get("/items/42?filter[kind]=a&tag=x&tag=y"));
        expect(res.status).toBe(200);
        expect(JSON.parse(res.body)).toEqual({id: "42", query: {filter: {kind: "a"}, tag: ["x", "y"]}});

        const missing = await request(get("/nothing-here"));
        expect(missing.status).toBe(404);
    });

    it("matches a route with three parameters in one path segment", async () => {
        const app = express(new Share("express-share-token", undefined));
        app.get("/span/:a-:b-:c", (req, res) => {
            res.json(req.params);
        });
        const {request} = serve(app);

        const res = await request(get("/span/10-20-30"));
        expect(res.status).toBe(200);
        expect(JSON.parse(res.body)).toEqual({a: "10", b: "20", c: "30"});

        expect((await request(get("/span/10-20"))).status).toBe(404);
    });

    it("parses json and extended urlencoded bodies and enforces the body size limit", async () => {
        const app = express(new Share("express-share-token", undefined));
        app.use(Express.json({limit: "1kb"}));
        app.use(Express.urlencoded({extended: true}));
        app.post("/echo", (req, res) => {
            res.json(req.body);
        });
        const {request} = serve(app);

        const json = await request(post("/echo", "application/json", Buffer.from(JSON.stringify({a: [1, 2], b: {c: "d"}}))));
        expect(json.status).toBe(200);
        expect(JSON.parse(json.body)).toEqual({a: [1, 2], b: {c: "d"}});

        const form = await request(post("/echo", "application/x-www-form-urlencoded", Buffer.from("user[name]=ada&tag=x&tag=y")));
        expect(form.status).toBe(200);
        expect(JSON.parse(form.body)).toEqual({user: {name: "ada"}, tag: ["x", "y"]});

        const large = await request(post("/echo", "application/json", Buffer.from(JSON.stringify({pad: "x".repeat(2048)}))));
        expect(large.status).toBe(413);
    });

    it("answers a gzip body followed by trailing bytes without an uncaught decoder error", async () => {
        const uncaught: unknown[] = [];
        const onUncaught = (err: unknown) => {
            uncaught.push(err);
        };
        process.on("uncaughtException", onUncaught);
        try {
            const app = express(new Share("express-share-token", undefined));
            app.use(Express.json());
            app.post("/echo", (req, res) => {
                res.json(req.body);
            });
            const {request} = serve(app);

            // a complete gzip member and one stray byte arrive first, so the decoder
            // finishes; the rest of the declared body arrives in a later chunk.
            const first = Buffer.concat([zlib.gzipSync(JSON.stringify({ok: true})), Buffer.from([0x00])]);
            const trailing = Buffer.alloc(64 * 1024, 0x58);
            const head = post("/echo", "application/json", Buffer.concat([first, trailing]), {"Content-Encoding": "gzip"})
                .subarray(0, -(first.length + trailing.length));
            const res = await request(Buffer.concat([head, first]), trailing);
            expect(res.status).toBe(200);
            expect(JSON.parse(res.body)).toEqual({ok: true});

            // give a still-piped decoder time to reach the trailing bytes and fail
            await new Promise((resolve) => setTimeout(resolve, 50));
            expect(uncaught).toEqual([]);
        } finally {
            process.off("uncaughtException", onUncaught);
        }
    });

    it("does not take the client address from X-Forwarded-For under a subnet trust setting", async () => {
        const app = express(new Share("express-share-token", undefined));
        // an IPv4-mapped subnet with a short prefix, the spelling that trusted every
        // IPv4 hop before proxy-addr 2.0.8
        app.set("trust proxy", "::ffff:10.0.0.0/8");
        app.get("/ip", (req, res) => {
            res.json({ip: req.ip ?? null, ips: req.ips});
        });
        const {request} = serve(app);

        const res = await request(get("/ip", {"X-Forwarded-For": "203.0.113.9"}));
        expect(res.status).toBe(200);
        expect(JSON.parse(res.body)).toEqual({ip: null, ips: []});
    });
});
