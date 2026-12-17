import NextAuth from "next-auth";
import GitHub from "next-auth/providers/github";
import Credentials from "next-auth/providers/credentials";

// The test-only credentials provider (W8-G1, docs/BACKLOG.md): a login and a
// shared secret, no password, no GitHub hop. It exists only so
// dashboard/scripts/e2e-signup.mjs can drive a real sign-in without a
// browser or a GitHub OAuth app. next-auth's provider list is static, so
// this provider is always registered, but authorize() refuses every attempt
// unless E2E_LOGIN_SECRET is set in the process environment: its presence in
// the provider list is inert everywhere that variable is absent.
//
// E2E_LOGIN_SECRET MUST NEVER be set on Vercel (or any deployment serving
// real users): it is the one thing standing between this provider and
// letting anyone sign in as anyone who guesses a login. It exists only for
// the local `clobberd -all-in-one` + `next start` loop the e2e script drives.
const e2eLoginSecret = process.env.E2E_LOGIN_SECRET;

const credentialsProvider = Credentials({
  id: "e2e",
  name: "E2E test login",
  credentials: {
    login: { label: "Login", type: "text" },
    secret: { label: "Secret", type: "password" },
  },
  async authorize(credentials) {
    if (!e2eLoginSecret) return null;
    const login =
      typeof credentials?.login === "string" ? credentials.login.trim() : "";
    const secret =
      typeof credentials?.secret === "string" ? credentials.secret : "";
    if (!login || secret !== e2eLoginSecret) return null;
    // Fabricate a stable id from the login, the same shape ensureUser
    // (src/lib/users.ts) expects from the GitHub callback's profile.id: a
    // string, unique per login, so repeated runs against the same login find
    // the same user instead of piling up new ones.
    const githubId = "e2e_" + login.toLowerCase();
    return { id: githubId, name: login, login };
  },
});

// JWT session strategy: no database is required for sessions. The Postgres
// tables hold users/orgs/environments/key metadata, never session state.
export const { handlers, auth, signIn, signOut } = NextAuth({
  trustHost: true,
  session: { strategy: "jwt" },
  // No `issuer` here on purpose. GitHub returns an RFC 9207 "iss" parameter on
  // the OAuth callback and beta.29 refuses any value but the one exact string
  // this option names, so naming one is naming the next outage: the string
  // pinned on 2026-08-25 was not the one GitHub sends, and sign-in was broken
  // for 17 days behind sessions that had already been issued (CLO-247). The
  // parameter is checked and dropped at the route instead, by origin:
  // src/app/api/auth/[...nextauth]/route.ts and lib/githubIssuer.ts. Naming an
  // issuer is safe again the day next-auth stops comparing it by equality.
  providers: [GitHub, credentialsProvider],
  callbacks: {
    jwt({ token, profile, user }) {
      if (profile) {
        const p = profile as { id?: number | string; login?: string };
        if (p.id !== undefined) token.githubId = String(p.id);
        if (p.login) token.login = p.login;
      } else if (user) {
        // The credentials provider's authorize() return value, shaped like
        // the GitHub profile branch above so ensureUser (src/lib/users.ts)
        // cannot tell the two apart.
        const u = user as { id?: string; login?: string };
        if (u.id !== undefined) token.githubId = u.id;
        if (u.login) token.login = u.login;
      }
      return token;
    },
    session({ session, token }) {
      const t = token as { githubId?: string; login?: string };
      session.githubId = t.githubId;
      session.login = t.login;
      return session;
    },
  },
});
