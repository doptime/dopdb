// dopdb — one framework, one source of truth.
//
// Entry points (see package.json "exports"):
//   import { collection, f, type Infer } from "@kequnyang/dopdb";          // shared schema
//   import { clientDb, apiClient }       from "@kequnyang/dopdb/client";    // browser (fetch)
//   import { serve, serverDb, defineApi } from "@kequnyang/dopdb/server";   // node + KVRocks
//
// The root + /client entries import nothing from node or ioredis, so the schema
// and the client are safe to bundle into a browser app. Only /server pulls the
// driver in.

// ---- shared: the single source of truth ----
export * from "./commands.js"; // the permission bits: HGet, StrSet, ReadOnly, All, ...
export {
  f,
  collection,
  Collection,
  Field,
  validate,
  prepareWrite,
  specOf,
  buildSpec,
  nanoid,
  strings,
  lists,
  sets,
  zsets,
  Entries,
  type Shape,
  type CollectionOpts,
  type Infer,
  type InferInput,
  type FieldKind,
  type FieldRules,
  type FieldSpec,
  type IndexSpec,
  type CollectionSpec,
  type SchemaSpec,
  type WriteSide,
  type ValidateOpts,
} from "./schema.js";

export {
  sanitizeFilter,
  type Filter,
} from "./sanitize.js";

export {
  DopdbError,
  ValidationError,
  UnauthorizedError,
  ForbiddenError,
  NotFoundError,
  ConflictError,
  MethodNotAllowedError,
  PayloadTooLargeError,
  errorFromResponse,
  type FieldIssue,
} from "./errors.js";

// ---- API endpoint types (shared) + the in-process handle factory ----
export {
  defineApi,
  runEndpoint,
  apiNames,
  type Endpoint,
  type ServerEndpoint,
  type ApiMap,
  type ApiContext,
  type DefineApiOptions,
} from "./api.js";

// ---- client (fetch); safe in the browser ----
export {
  clientDb,
  apiClient,
  type Db,
  type DbApi,
  type HashApi,
  type StringApi,
  type ListApi,
  type SetApi,
  type ZSetApi,
  type ZMember,
  type ClientOptions,
  type ApiClient,
  type FindOpt,
  type TokenGetter,
  type WatchEvent,
  type WatchHandler,
  type WatchOp,
  type Unsubscribe,
  type WatchOptions,
} from "./client.js";
