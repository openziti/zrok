import {describe, expect, it} from "vitest";
import {setLogLevel} from "../src";

describe("OpenZiti native binding", () => {
    it("sets the native log level without a controller", () => {
        expect(() => setLogLevel(0)).not.toThrow();
    });
});
