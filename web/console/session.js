// Who is looking, the org on screen, and what the server last said about it.

export let me = null; // a person or a machine's session, their orgs, and how people sign in
export let org = ""; // the org's ID; opening another org loads the page again
export let state = null; // null until the org's first answer
export const setMe = (value) => { me = value; };
export const setOrg = (id) => { org = id; };
export const setState = (value) => { state = value; };

// On a tailnet the connection is the sign-in: there is no session, and machines join by their device.
// With grants_only, the tailnet's policy alone says who is in which org.
export const onTailnet = () => !!me?.tailnet;
export const grantsOnly = () => !!me?.grants_only;

// On a server nobody signs in to, a machine's session is all there is, and does what a person would.
export const noSignIn = () => !me.user && !me.logins.length;

export const isOwner = () => state?.role === "owner";
export const isMe = (person) => person.id === me.user?.id;
export const orgName = () => state.org_name || state.org;

// inOrg names the org on a person's calls; a machine's session is for one org already.
export const inOrg = (path) => (me.user ? withQuery(path, "org", org) : path);
export const withQuery = (path, name, value) => path + (path.includes("?") ? "&" : "?") + name + "=" + encodeURIComponent(value);
export const orgURL = (id) => "/?org=" + encodeURIComponent(id);

// refresh reads the org again and draws it. app.js says how, so pages need not know who draws them.
let read;
export const onRefresh = (fn) => { read = fn; };
export const refresh = () => read();
