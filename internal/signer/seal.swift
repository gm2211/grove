// Encrypts stdin to a key that lives in this Mac's Secure Enclave, and decrypts it again.
//
//   seal: plaintext on stdin, sealed JSON on stdout
//   open: sealed JSON on stdin, plaintext on stdout
//
// The sealed JSON holds the Enclave's own wrapping of the private key, which only the Enclave that
// made it can use. The file is worthless on any other Mac; on this one it opens for whoever can
// read it, so its mode (0600, the signer's user) still matters. No password and no keychain item.
import CryptoKit
import Foundation

struct Sealed: Codable {
    var version = 1
    let enclaveKey: Data
    let ephemeral: Data
    let box: Data
}

func fail(_ why: String) -> Never {
    FileHandle.standardError.write(Data((why + "\n").utf8))
    exit(1)
}

func boxKey(_ secret: SharedSecret, _ enclaveKey: Data, _ ephemeral: Data) -> SymmetricKey {
    secret.hkdfDerivedSymmetricKey(
        using: SHA256.self, salt: Data(SHA256.hash(data: enclaveKey)),
        sharedInfo: Data("grove signer v1".utf8) + ephemeral, outputByteCount: 32)
}

guard SecureEnclave.isAvailable else { fail("this Mac has no Secure Enclave") }
let input = FileHandle.standardInput.readDataToEndOfFile()
do {
    switch CommandLine.arguments.dropFirst().first {
    case "seal":
        guard let access = SecAccessControlCreateWithFlags(
            nil, kSecAttrAccessibleAfterFirstUnlockThisDeviceOnly, .privateKeyUsage, nil)
        else { fail("no access control") }
        let key = try SecureEnclave.P256.KeyAgreement.PrivateKey(accessControl: access)
        let once = P256.KeyAgreement.PrivateKey()
        let ephemeral = once.publicKey.x963Representation
        let secret = try once.sharedSecretFromKeyAgreement(with: key.publicKey)
        let box = try AES.GCM.seal(input, using: boxKey(secret, key.dataRepresentation, ephemeral))
        let sealed = Sealed(enclaveKey: key.dataRepresentation, ephemeral: ephemeral, box: box.combined!)
        FileHandle.standardOutput.write(try JSONEncoder().encode(sealed))
    case "open":
        let sealed = try JSONDecoder().decode(Sealed.self, from: input)
        guard sealed.version == 1 else { fail("sealed by a newer grove") }
        let key = try SecureEnclave.P256.KeyAgreement.PrivateKey(dataRepresentation: sealed.enclaveKey)
        let secret = try key.sharedSecretFromKeyAgreement(
            with: P256.KeyAgreement.PublicKey(x963Representation: sealed.ephemeral))
        let box = try AES.GCM.SealedBox(combined: sealed.box)
        FileHandle.standardOutput.write(
            try AES.GCM.open(box, using: boxKey(secret, sealed.enclaveKey, sealed.ephemeral)))
    default:
        fail("usage: grove-seal seal|open")
    }
} catch {
    fail("\(error)")
}
