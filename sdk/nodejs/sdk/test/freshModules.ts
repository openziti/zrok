// with --no-isolate, the test files that share a worker also share its module cache. an
// sdk module is bound to its dependencies when it is first loaded, so one that an earlier
// file loaded keeps calling the api that file had, and a vi.mock() in a later file does not
// reach it. this setup file, registered in vitest.config.ts, empties the cache before each
// test file, so that the sdk modules a file imports always bind to that file's own mocks.
//
// it is not part of isolatedHome.ts because the fixtures import that file: emptying the
// cache while a test file's imports are loading would give the file two copies of a module.

import {vi} from "vitest";

vi.resetModules();
