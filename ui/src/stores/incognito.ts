import { persistentStore } from "./persistent";

/**
 * When on, every inference request the UI sends asks llama-swap not to store
 * a capture of it. The server honors that only for a signed-in key holding
 * the allowHeaderFlag: no-capture grant (root included).
 */
export const incognito = persistentStore<boolean>("incognito", false);
