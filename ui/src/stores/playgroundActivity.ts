import { writable, derived } from "svelte/store";

const chatStreaming = writable(false);
const imageGenerating = writable(false);
const videoGenerating = writable(false);
const speechGenerating = writable(false);
const audioTranscribing = writable(false);
const realtimeConnected = writable(false);
const rerankLoading = writable(false);
const embeddingsLoading = writable(false);

/**
 * The Docs Agent's flag. It is not part of playgroundActivity: Help is its own
 * page, so its sidebar link is the one that should show the work.
 */
export const docsAgentStreaming = writable(false);

export const playgroundActivity = derived(
  [chatStreaming, imageGenerating, videoGenerating, speechGenerating, audioTranscribing, realtimeConnected, rerankLoading, embeddingsLoading],
  ([$chat, $image, $video, $speech, $audio, $realtime, $rerank, $embeddings]) => $chat || $image || $video || $speech || $audio || $realtime || $rerank || $embeddings
);

export const playgroundStores = {
  chatStreaming,
  imageGenerating,
  videoGenerating,
  speechGenerating,
  audioTranscribing,
  realtimeConnected,
  rerankLoading,
  embeddingsLoading,
};
