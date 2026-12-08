import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from "react";
import { api } from "../lib/api";
import { loadPrefs } from "../lib/prefs";
import { clearUserState } from "../lib/session";
import { setUnauthorizedHandler } from "../lib/unauthorized";
import { stopLive } from "../lib/live";
import type { User } from "../lib/types";

interface AuthState {
  user: User | null;
  loading: boolean;
  needsSetup: boolean;
  refresh: () => Promise<void>;
  setUser: (u: User | null) => void;
  logout: () => Promise<void>;
  /** True after the server ended the session under an open tab (#394), until the next sign-in. */
  sessionEnded: boolean;
}

const Ctx = createContext<AuthState>(null as unknown as AuthState);

export function AuthProvider({ children }: { children: ReactNode }) {
  const [user, setUserState] = useState<User | null>(null);
  const [sessionEnded, setSessionEnded] = useState(false);
  // The signed-in user as the 401 handler sees it: a ref, so the handler is
  // registered once and the first 401 of a burst is the only one that acts.
  const userRef = useRef<User | null>(null);
  const setUser = (u: User | null) => {
    userRef.current = u;
    if (u) setSessionEnded(false);
    setUserState(u);
  };
  const [needsSetup, setNeedsSetup] = useState(false);
  const [loading, setLoading] = useState(true);

  const refresh = async () => {
    try {
      const status = await api.authStatus();
      setNeedsSetup(status.needsSetup);
      if (!status.needsSetup) {
        try {
          const me = await api.me();
          await loadPrefs(); // populate the prefs cache before the app renders
          setUser(me);
        } catch {
          setUser(null);
        }
      }
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void refresh();
  }, []);

  // A 401 from any call while signed in means the session is gone (expired,
  // revoked elsewhere, password changed). Go back to the sign-in screen once:
  // every poll in flight answers 401 too, and they must not each sign out
  // again or leave the pages showing their failures as empty lists.
  useEffect(() => {
    setUnauthorizedHandler(() => {
      if (!userRef.current) return;
      userRef.current = null;
      clearUserState();
      stopLive();
      setSessionEnded(true);
      setUserState(null);
    });
    return () => setUnauthorizedHandler(null);
  }, []);

  const logout = async () => {
    await api.logout();
    clearUserState();
    stopLive();
    setUser(null);
    setSessionEnded(false);
  };

  return (
    <Ctx.Provider value={{ user, loading, needsSetup, refresh, setUser, logout, sessionEnded }}>
      {children}
    </Ctx.Provider>
  );
}

export const useAuth = () => useContext(Ctx);
