import { writable } from "svelte/store";
import { persistentStore } from "./persistent";

export const supportChatOpen = persistentStore("support-chat-open", false);
export const supportChatFrame = persistentStore("support-chat-frame", {
  width: 400,
  height: 600,
  right: 24,
  bottom: 24,
});
export const supportChatUnread = writable(false);

export function openSupportChat() {
  supportChatUnread.set(false);
  supportChatOpen.set(true);
}
