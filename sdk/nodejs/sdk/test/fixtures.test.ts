import {describe, it, expect} from "vitest";
import {mockRoot} from "./fixtures";

describe("mockRoot", () => {
    it("should default to an api endpoint that cannot resolve", async () => {
        let root = mockRoot();
        expect(new URL(root.apiEndpoint().endpoint).hostname).toMatch(/\.invalid$/);
        expect(new URL((await root.client()).basePath).hostname).toMatch(/\.invalid$/);
    });

    it("should keep an explicit api endpoint", async () => {
        let root = mockRoot({apiEndpoint: "http://127.0.0.1:18080"});
        expect(root.apiEndpoint().endpoint).toBe("http://127.0.0.1:18080");
        expect((await root.client()).basePath).toBe("http://127.0.0.1:18080/api/v2");
    });
});
