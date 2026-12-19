Throwaway self-signed P-384 certificates for `test/incus.test.ts`, shaped like
Incus's own server certificate (not a CA, names that are not the address the
client dials). They protect nothing; never use them outside the tests.
