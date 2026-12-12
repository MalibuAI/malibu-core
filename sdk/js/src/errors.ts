export const EHBPErrorCode = {
  InvalidKeyConfig: "INVALID_KEY_CONFIG",
  UnsupportedSuite: "UNSUPPORTED_SUITE",
  InvalidEncapsulatedKey: "INVALID_ENCAPSULATED_KEY",
  HPKESetupFailed: "HPKE_SETUP_FAILED",
  MissingResponseNonce: "MISSING_RESPONSE_NONCE",
  UnexpectedRedirect: "UNEXPECTED_REDIRECT",
  InvalidResponseNonce: "INVALID_RESPONSE_NONCE",
  DuplicateResponseNonce: "DUPLICATE_RESPONSE_NONCE",
  KeyConfigMismatch: "KEY_CONFIG_MISMATCH",
  FramingTruncated: "FRAMING_TRUNCATED",
  ChunkTooLarge: "CHUNK_TOO_LARGE",
  AEADDecryptFailed: "AEAD_DECRYPT_FAILED",
  SequenceOverflow: "SEQUENCE_OVERFLOW",
  InvalidInput: "INVALID_INPUT",
  AttestationFailed: "ATTESTATION_FAILED",
  InsecureTransport: "INSECURE_TRANSPORT",
} as const;

export type EHBPErrorCodeType = (typeof EHBPErrorCode)[keyof typeof EHBPErrorCode];

export class MalibuEHBPError extends Error {
  readonly code: EHBPErrorCodeType;

  constructor(code: EHBPErrorCodeType, message: string, options?: { cause?: unknown }) {
    super(`${code}: ${message}`, options);
    this.name = "MalibuEHBPError";
    this.code = code;
  }
}
