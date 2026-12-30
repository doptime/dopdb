import { collection, f } from "@kequnyang/dopdb";

export const schema = {
  users: collection({
    name: f.string(),
    email: f.string().unique(),
    age: f.number().optional(),
    owner: f.string().bind("@uid"), // filled in by the server from the caller's token
  })
    .named("users")
    .ownerScope("owner"),
};
