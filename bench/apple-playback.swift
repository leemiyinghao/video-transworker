import AVFoundation
import CoreVideo
import Foundation

@MainActor
func checkPlayback(_ path: String) async throws {
    let item = AVPlayerItem(url: URL(fileURLWithPath: path))
    let video = AVPlayerItemVideoOutput(pixelBufferAttributes: [
        kCVPixelBufferPixelFormatTypeKey as String: kCVPixelFormatType_32BGRA
    ])
    item.add(video)
    let player = AVPlayer(playerItem: item)
    player.isMuted = true
    defer { player.pause() }

    let clock = ContinuousClock()
    let deadline = clock.now + .seconds(15)
    var playedOpening = false
    var tailTime: CMTime?
    player.play()

    while clock.now < deadline {
        if item.status == .failed || player.status == .failed {
            throw item.error ?? player.error ?? PlaybackError.failed
        }
        let current = player.currentTime()
        if item.status == .readyToPlay, video.hasNewPixelBuffer(forItemTime: current),
           let pixels = video.copyPixelBuffer(forItemTime: current, itemTimeForDisplay: nil),
           hasVisiblePixels(pixels) {
            if let tailTime {
                if current.seconds >= tailTime.seconds - 0.1 {
                    return
                }
            } else {
                playedOpening = true
                let length = item.duration.seconds
                if length.isFinite && length > 0 {
                    let tail = CMTime(seconds: length * 0.75, preferredTimescale: 600)
                    tailTime = tail
                    player.seek(to: tail, toleranceBefore: .zero, toleranceAfter: .zero) { _ in }
                }
            }
        }
        try await Task.sleep(for: .milliseconds(20))
    }
    throw playedOpening ? PlaybackError.noTailFrame : PlaybackError.noOpeningFrame
}

func hasVisiblePixels(_ frame: CVPixelBuffer) -> Bool {
    guard CVPixelBufferLockBaseAddress(frame, .readOnly) == kCVReturnSuccess else { return false }
    defer { CVPixelBufferUnlockBaseAddress(frame, .readOnly) }
    guard let address = CVPixelBufferGetBaseAddress(frame) else { return false }
    let pixels = address.assumingMemoryBound(to: UInt8.self)
    let width = CVPixelBufferGetWidth(frame)
    let height = CVPixelBufferGetHeight(frame)
    let stride = CVPixelBufferGetBytesPerRow(frame)
    for y in Swift.stride(from: height / 16, to: height, by: max(1, height / 8)) {
        for x in Swift.stride(from: width / 16, to: width, by: max(1, width / 8)) {
            let pixel = y * stride + x * 4
            if max(pixels[pixel], pixels[pixel + 1], pixels[pixel + 2]) > 32 {
                return true
            }
        }
    }
    return false
}

enum PlaybackError: String, LocalizedError {
    case failed = "AVPlayer failed"
    case noOpeningFrame = "AVPlayer did not display visible video at the opening"
    case noTailFrame = "AVPlayer did not display visible video after seeking"

    var errorDescription: String? { rawValue }
}

let paths = Array(CommandLine.arguments.dropFirst())
guard !paths.isEmpty else {
    FileHandle.standardError.write(Data("Usage: swift bench/apple-playback.swift FILE.mp4 [...]\n".utf8))
    exit(2)
}

var failed = false
for path in paths {
    do {
        try await checkPlayback(path)
        print("AVPlayer decoded and sought successfully: \(path)")
    } catch {
        let failure = error as NSError
        let underlying = (failure.userInfo[NSUnderlyingErrorKey] as? NSError).map {
            ", underlying \($0.domain) \($0.code)"
        } ?? ""
        FileHandle.standardError.write(Data("\(path): \(failure.localizedDescription) (\(failure.domain) \(failure.code)\(underlying))\n".utf8))
        failed = true
    }
}
exit(failed ? 1 : 0)
