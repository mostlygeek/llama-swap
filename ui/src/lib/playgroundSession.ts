const SESSION_ALPHABET = "abcdefghijklmnopqrstuvwxyz0123456789";
const SESSION_SUFFIX_LENGTH = 5;

function createPlaygroundSessionID(): string {
  const alphabetLength = SESSION_ALPHABET.length;
  const maxValidByte = 255 - (256 % alphabetLength);
  let suffix = "";
  const random = crypto.getRandomValues(new Uint8Array(SESSION_SUFFIX_LENGTH));
  for (let i = 0; i < SESSION_SUFFIX_LENGTH; i++) {
    let value: number;
    do {
      value = random[i];
    } while (value > maxValidByte);
    suffix += SESSION_ALPHABET[value % alphabetLength];
  }
  return `lspg-${suffix}`;
}

// Module initialization runs once per UI load, so every Playground request
// made by this page shares one session identifier.
export const playgroundSessionID = createPlaygroundSessionID();

export const playgroundSessionHeaders = {
  "X-Session-ID": playgroundSessionID,
} as const;

export function playgroundRequestHeaders(gpuOverride = ""): Record<string, string> {
  return {
    ...playgroundSessionHeaders,
    ...(gpuOverride ? { "X-Llama-Swap-GPU": gpuOverride } : {}),
  };
}
