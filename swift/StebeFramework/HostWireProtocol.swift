// Line-delimited JSON protocol between a Catalyst host process and the Go broker (`internal/hostpool`).
// It uses descriptors 3 (in) and 4 (out) so anything the app prints to stdout cannot corrupt it.

import Darwin
import Foundation

enum HostWire {
    struct Envelope<Payload: Codable>: Codable {
        var kind: String = ""
        var id: String = ""
        var ok: Bool = true
        var error: String = ""
        /// Set on the last attempt: do the work even when a consistency check fails, and report a warning.
        var lastAttempt: Bool = false
        /// On a request: needs a process that has not replayed anything yet.
        var fresh: Bool = false
        /// On a reply: this process cannot be reset, for example because the app holds a database open.
        var retire: Bool = false
        var payload: Payload?
    }

    struct Header: Decodable {
        let kind: String
        let id: String
    }

    private nonisolated(unsafe) static var input: UnsafeMutablePointer<FILE>? = fdopen(3, "r")
    private nonisolated(unsafe) static var output: UnsafeMutablePointer<FILE>? = fdopen(4, "w")

    /// Apps can report infinite or NaN accessibility frames, which plain JSON cannot hold.
    private static let encoder: JSONEncoder = {
        let encoder = JSONEncoder()
        encoder.nonConformingFloatEncodingStrategy = .convertToString(positiveInfinity: "inf", negativeInfinity: "-inf", nan: "nan")
        return encoder
    }()

    static let decoder: JSONDecoder = {
        let decoder = JSONDecoder()
        decoder.nonConformingFloatDecodingStrategy = .convertFromString(positiveInfinity: "inf", negativeInfinity: "-inf", nan: "nan")
        return decoder
    }()

    static func send<Payload: Codable>(_ envelope: Envelope<Payload>) {
        guard let output else { exit(0) }
        var data: Data
        do {
            data = try encoder.encode(envelope)
        } catch {
            fputs("stebe-host: could not encode a broker message: \(error)\n", stderr)
            exit(70)
        }
        data.append(0x0A)
        let written = data.withUnsafeBytes { fwrite($0.baseAddress, 1, $0.count, output) }
        if written != data.count || fflush(output) != 0 { exit(0) }
    }

    /// Blocks for the next message. Returns nil when the broker closes the pipe.
    static func receive() -> Data? {
        var line: UnsafeMutablePointer<CChar>?
        var capacity = 0
        defer { free(line) }
        let count = getline(&line, &capacity, input)
        guard count > 0, let line else { return nil }
        return Data(bytes: line, count: count)
    }
}
