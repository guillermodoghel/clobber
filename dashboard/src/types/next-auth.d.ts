import { DefaultSession } from "next-auth";

declare module "next-auth" {
  interface Session {
    githubId?: string;
    login?: string;
    user?: DefaultSession["user"];
  }
}

declare module "next-auth/jwt" {
  interface JWT {
    githubId?: string;
    login?: string;
  }
}
