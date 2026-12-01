import AVFoundation
import Cocoa
import CoreMedia
import CoreVideo
import FlutterMacOS
import IOKit.pwr_mgt
import Mxpyrdcore
import Security
import VideoToolbox

// 墨雪飘影远程 macOS 控制端（mxpyrd_macos）的原生部分，全部放在这一个文件里：
// - MainFlutterWindow：窗口与插件注册
// - CorePlugin：Flutter <-> Go 核心（Mxpyrdcore.framework，gomobile 生成），多标签时每个连接一份
// - AudioOut：对方声音（Go 解 Opus，AVAudioEngine 播放）
// - VideoDecoder：VideoToolbox 硬件解码 H.264 / H.265，输出到 Flutter 纹理
// 只做控制端（控制 Windows 和安卓），不做被控。

class MainFlutterWindow: NSWindow {
  private var plugin: CorePlugin?

  override func awakeFromNib() {
    let flutterViewController = FlutterViewController()
    let windowFrame = self.frame
    self.contentViewController = flutterViewController
    self.setFrame(windowFrame, display: true)
    self.minSize = NSSize(width: 640, height: 420)
    self.title = "墨雪飘影远程"

    RegisterGeneratedPlugins(registry: flutterViewController)
    let registrar = flutterViewController.registrar(forPlugin: "MxpyrdCorePlugin")
    plugin = CorePlugin(registrar: registrar, window: self)

    super.awakeFromNib()
  }
}

// MARK: - Flutter <-> Go core

/// One connection (one tab): the Go session, its decoder / texture and its sound output.
final class Conn {
  let id: Int
  let session: MxpyrdcoreSession
  let decoder: VideoDecoder
  let textureId: Int64
  let audio: AudioOut
  init(id: Int, session: MxpyrdcoreSession, decoder: VideoDecoder, textureId: Int64, audio: AudioOut) {
    self.id = id
    self.session = session
    self.decoder = decoder
    self.textureId = textureId
    self.audio = audio
  }
}

final class CorePlugin: NSObject, FlutterStreamHandler {
  private var events: FlutterEventSink?
  private var conns: [Int: Conn] = [:]
  private var nextId = 1
  private let textures: FlutterTextureRegistry
  private weak var window: NSWindow?
  private var sleepAssertion: IOPMAssertionID = 0
  private var lastCrashText = ""
  private static let keychainService = "cn.mxpy.rd.macos"

  init(registrar: FlutterPluginRegistrar, window: NSWindow) {
    textures = registrar.textures
    self.window = window
    super.init()
    setupCrashFile()
    FlutterEventChannel(name: "mxpyrd/events", binaryMessenger: registrar.messenger).setStreamHandler(self)
    FlutterMethodChannel(name: "mxpyrd/core", binaryMessenger: registrar.messenger).setMethodCallHandler { [weak self] call, result in
      guard let self = self else { result(nil); return }
      self.handle(call, result)
    }
  }

  func onListen(withArguments arguments: Any?, eventSink: @escaping FlutterEventSink) -> FlutterError? {
    events = eventSink
    return nil
  }

  func onCancel(withArguments arguments: Any?) -> FlutterError? {
    events = nil
    return nil
  }

  /// Go panics are written to crash.txt; the previous run's report is shown once in the log.
  private func setupCrashFile() {
    let fm = FileManager.default
    guard let base = fm.urls(for: .applicationSupportDirectory, in: .userDomainMask).first else { return }
    let dir = base.appendingPathComponent("cn.mxpy.rd.macos", isDirectory: true)
    try? fm.createDirectory(at: dir, withIntermediateDirectories: true)
    let file = dir.appendingPathComponent("crash.txt")
    if let old = try? String(contentsOf: file, encoding: .utf8) {
      lastCrashText = old.trimmingCharacters(in: .whitespacesAndNewlines)
    }
    try? fm.removeItem(at: file)
    var err: NSError?
    _ = MxpyrdcoreSetCrashFile(file.path, &err)
  }

  private func handle(_ call: FlutterMethodCall, _ result: @escaping FlutterResult) {
    let a = call.arguments as? [String: Any] ?? [:]
    func i(_ k: String) -> Int { (a[k] as? NSNumber)?.intValue ?? 0 }
    func b(_ k: String) -> Bool { (a[k] as? Bool) ?? false }
    func s(_ k: String) -> String { (a[k] as? String) ?? "" }
    let c = conns[i("sid")]
    let ss = c?.session
    switch call.method {
    case "version": result(MxpyrdcoreVersion)
    case "audioSupported": result(MxpyrdcoreAudioSupported())
    case "lastCrash":
      let t = lastCrashText
      lastCrashText = ""
      result(t)
    case "deviceName": result(Host.current().localizedName ?? "Mac")
    case "isCellular": result(false)
    case "peerKind":
      var err: NSError?
      let k = MxpyrdcoreParsePeerKind(s("peer"), &err)
      result(err == nil ? k : "")
    case "parseShare": result(MxpyrdcoreParseShareText(s("t")))
    case "keepScreenOn": keepAwake(b("on")); result(nil)
    case "toggleFullScreen": window?.toggleFullScreen(nil); result(nil)
    case "isFullScreen": result(window?.styleMask.contains(.fullScreen) ?? false)
    case "secureGet": result(Self.keychainGet(s("k")))
    case "secureSet": Self.keychainSet(s("k"), s("v")); result(nil)
    case "secureDelete": Self.keychainDelete(s("k")); result(nil)
    case "connect": result(connect(peer: s("peer"), password: s("password"), a))
    case "close": closeConn(i("sid")); result(nil)
    case "stats": result(ss?.statsText() ?? "")
    case "status": result(ss?.statusJSON() ?? "")
    case "decodeInfo": result(c?.decoder.info() ?? [:])
    case "audioText": result(ss?.audioText() ?? "")
    case "setAudio": ss?.setAudio(b("on")); result(nil)
    case "peerIsMobile": result(ss?.peerIsMobile() ?? false)
    case "mouseMove": ss?.mouseMove(i("x"), ny: i("y")); result(nil)
    case "button": ss?.mouseButton(i("b"), down: b("down"), nx: i("x"), ny: i("y")); result(nil)
    case "click": ss?.click(i("b"), nx: i("x"), ny: i("y")); result(nil)
    case "wheel": ss?.wheel(i("d")); result(nil)
    case "key": ss?.key(i("vk"), down: b("down")); result(nil)
    case "combo": ss?.combo(s("vks")); result(nil)
    case "typeText":
      let t = s("t")
      DispatchQueue.global().async { ss?.typeText(t) }
      result(nil)
    case "clipboard": ss?.sendClipboard(s("t")); result(nil)
    case "sas": ss?.sendSAS(); result(nil)
    case "lock": ss?.lockScreen(); result(nil)
    case "quality": ss?.setQuality(i("q")); result(nil)
    case "monitor": ss?.selectMonitor(i("i")); result(nil)
    case "requestKey": c?.decoder.reset(); ss?.requestKey(); result(nil)
    default: result(FlutterMethodNotImplemented)
    }
  }

  fileprivate func emit(_ sid: Int, _ type: String, _ data: [String: Any]) {
    DispatchQueue.main.async { [weak self] in
      var d = data
      d["type"] = type
      d["sid"] = sid
      self?.events?(d)
    }
  }

  private func keepAwake(_ on: Bool) {
    if on {
      if sleepAssertion == 0 {
        IOPMAssertionCreateWithName(kIOPMAssertionTypePreventUserIdleDisplaySleep as CFString,
                                    IOPMAssertionLevel(kIOPMAssertionLevelOn),
                                    "墨雪飘影远程：远程控制中" as CFString, &sleepAssertion)
      }
    } else if sleepAssertion != 0 {
      IOPMAssertionRelease(sleepAssertion)
      sleepAssertion = 0
    }
  }

  /// Starts a new connection; returns ["sid", "texture"] (sid 0 on failure).
  private func connect(peer: String, password: String, _ a: [String: Any]) -> [String: Any] {
    let sid = nextId
    nextId += 1
    let dec = VideoDecoder(registry: textures) { [weak self] in self?.conns[sid]?.session.requestKey() }
    dec.log = { [weak self] m in self?.emit(sid, "log", ["message": m]) }
    let tex = textures.register(dec)
    dec.textureId = tex

    guard let o = MxpyrdcoreNewOptions() else { return ["sid": 0, "texture": -1] }
    o.mode = a["mode"] as? String ?? "auto"
    o.server = a["server"] as? String ?? ""
    o.token = a["token"] as? String ?? ""
    o.serverKey = a["serverKey"] as? String ?? ""
    o.stun = a["stun"] as? String ?? ""
    o.punchTimeout = (a["punchTimeout"] as? NSNumber)?.intValue ?? 0
    o.codec = a["codec"] as? String ?? "auto"
    o.h265 = (a["h265"] as? Bool ?? true) && VideoDecoder.hasHEVC
    o.noUDP = a["noUDP"] as? Bool ?? false
    o.maxKbps = (a["maxKbps"] as? NSNumber)?.intValue ?? 0
    o.maxWidth = (a["maxWidth"] as? NSNumber)?.intValue ?? 0
    o.fps = (a["fps"] as? NSNumber)?.intValue ?? 30
    o.deviceName = a["deviceName"] as? String ?? "Mac"
    o.audio = a["audio"] as? Bool ?? false

    let l = Listener(owner: self, sid: sid, decoder: dec)
    guard let s = MxpyrdcoreNewSession(l) else {
      dec.invalidate()
      textures.unregisterTexture(tex)
      return ["sid": 0, "texture": -1]
    }
    let out = AudioOut()
    out.log = { [weak self] m in self?.emit(sid, "log", ["message": m]) }
    s.setAudioOutput(out)
    conns[sid] = Conn(id: sid, session: s, decoder: dec, textureId: tex, audio: out)
    s.connect(peer, password: password, opts: o)
    return ["sid": sid, "texture": tex]
  }

  private func closeConn(_ sid: Int) {
    guard let c = conns.removeValue(forKey: sid) else { return }
    // Session.Close waits for the player to stop; keep it off the main thread.
    let s = c.session
    DispatchQueue.global().async {
      s.close()
      c.audio.close()
    }
    c.decoder.invalidate()
    textures.unregisterTexture(c.textureId)
  }

  // MARK: Keychain (saved passwords of recent connections)

  private static func keychainQuery(_ key: String) -> [String: Any] {
    [kSecClass as String: kSecClassGenericPassword,
     kSecAttrService as String: keychainService,
     kSecAttrAccount as String: key]
  }

  static func keychainGet(_ key: String) -> String? {
    var q = keychainQuery(key)
    q[kSecReturnData as String] = true
    q[kSecMatchLimit as String] = kSecMatchLimitOne
    var out: AnyObject?
    guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let d = out as? Data else { return nil }
    return String(data: d, encoding: .utf8)
  }

  static func keychainSet(_ key: String, _ value: String) {
    keychainDelete(key)
    var q = keychainQuery(key)
    q[kSecValueData as String] = Data(value.utf8)
    SecItemAdd(q as CFDictionary, nil)
  }

  static func keychainDelete(_ key: String) {
    SecItemDelete(keychainQuery(key) as CFDictionary)
  }

  /// Receives callbacks from Go (any thread) for one connection.
  final class Listener: NSObject, MxpyrdcoreListenerProtocol {
    weak var owner: CorePlugin?
    let sid: Int
    let decoder: VideoDecoder
    init(owner: CorePlugin, sid: Int, decoder: VideoDecoder) {
      self.owner = owner
      self.sid = sid
      self.decoder = decoder
    }
    func onState(_ state: Int, message: String?) { owner?.emit(sid, "state", ["state": state, "message": message ?? ""]) }
    func onScreen(_ width: Int, height: Int, monitors: Int) {
      owner?.emit(sid, "screen", ["width": width, "height": height, "monitors": monitors])
    }
    func onVideoFormat(_ codec: Int, width: Int, height: Int) {
      decoder.configure(codec: codec, width: width, height: height)
      owner?.emit(sid, "format", ["codec": codec, "width": width, "height": height])
    }
    func onVideo(_ data: Data?, key: Bool) { if let d = data { decoder.push(d, key: key) } }
    func onCursor(_ nx: Int, ny: Int, shape: Int) { owner?.emit(sid, "cursor", ["x": nx, "y": ny, "shape": shape]) }
    func onClipboard(_ text: String?) { owner?.emit(sid, "clipboard", ["text": text ?? ""]) }
    func onLog(_ message: String?) { owner?.emit(sid, "log", ["message": message ?? ""]) }
  }
}

// MARK: - Sound output

/// The remote sound: Go (Opus decode + jitter buffer) writes 48 kHz stereo
/// float32 into a ring buffer, AVAudioEngine plays it on the default output.
final class AudioOut: NSObject, MxpyrdcoreAudioOutputProtocol {
  static let rate = 48000.0
  private let capacity = 48000 / 4 // frames, 250 ms
  private var ring: [Float]
  private var readPos = 0
  private var count = 0 // frames queued
  private var lock = os_unfair_lock()
  private var engine: AVAudioEngine?
  private var node: AVAudioSourceNode?
  private var observer: NSObjectProtocol?
  var log: ((String) -> Void)?

  override init() {
    ring = [Float](repeating: 0, count: capacity * 2)
    super.init()
  }

  func open() -> String {
    close()
    let e = AVAudioEngine()
    guard let fmt = AVAudioFormat(standardFormatWithSampleRate: Self.rate, channels: 2) else { return "声音格式不支持" }
    let n = AVAudioSourceNode(format: fmt) { [weak self] _, _, frameCount, abl -> OSStatus in
      self?.render(Int(frameCount), UnsafeMutableAudioBufferListPointer(abl))
      return noErr
    }
    e.attach(n)
    e.connect(n, to: e.mainMixerNode, format: fmt)
    e.prepare()
    do {
      try e.start()
    } catch {
      return "无法打开播放设备：\(error.localizedDescription)"
    }
    engine = e
    node = n
    // Output device changed (headphones plugged in, AirPods…): restart on the new one.
    observer = NotificationCenter.default.addObserver(forName: .AVAudioEngineConfigurationChange, object: e, queue: .main) { [weak self] _ in
      guard let self = self, let e = self.engine else { return }
      do {
        try e.start()
        self.log?("播放设备已变化，声音改从新设备输出")
      } catch {
        self.log?("播放设备变化后重新打开失败：\(error.localizedDescription)")
      }
    }
    return ""
  }

  private func render(_ frames: Int, _ bufs: UnsafeMutableAudioBufferListPointer) {
    guard bufs.count >= 2,
          let l = bufs[0].mData?.assumingMemoryBound(to: Float.self),
          let r = bufs[1].mData?.assumingMemoryBound(to: Float.self) else { return }
    os_unfair_lock_lock(&lock)
    let n = min(frames, count)
    var p = readPos
    for i in 0..<n {
      l[i] = ring[p * 2]
      r[i] = ring[p * 2 + 1]
      p += 1
      if p == capacity { p = 0 }
    }
    readPos = p
    count -= n
    os_unfair_lock_unlock(&lock)
    for i in n..<frames {
      l[i] = 0
      r[i] = 0
    }
  }

  func bufferFrames() -> Int { capacity }

  func queued() -> Int {
    os_unfair_lock_lock(&lock)
    defer { os_unfair_lock_unlock(&lock) }
    return count
  }

  func write(_ data: Data?) {
    guard let d = data, !d.isEmpty else { return }
    d.withUnsafeBytes { raw in
      let src = raw.bindMemory(to: Float.self)
      let frames = src.count / 2
      os_unfair_lock_lock(&lock)
      var w = (readPos + count) % capacity
      let room = capacity - count
      let n = min(frames, room)
      for i in 0..<n {
        ring[w * 2] = src[i * 2]
        ring[w * 2 + 1] = src[i * 2 + 1]
        w += 1
        if w == capacity { w = 0 }
      }
      count += n
      os_unfair_lock_unlock(&lock)
    }
  }

  func close() {
    if let o = observer {
      NotificationCenter.default.removeObserver(o)
      observer = nil
    }
    engine?.stop()
    if let n = node { engine?.detach(n) }
    engine = nil
    node = nil
    os_unfair_lock_lock(&lock)
    readPos = 0
    count = 0
    os_unfair_lock_unlock(&lock)
  }
}

// MARK: - VideoToolbox decoder

/// Hardware H.264 / HEVC decoding with VideoToolbox into a FlutterTexture.
/// Annex-B access units from the Go core are converted to length-prefixed
/// (AVCC / HVCC) samples; the newest decoded CVPixelBuffer is handed to
/// Flutter on copyPixelBuffer.
final class VideoDecoder: NSObject, FlutterTexture {
  static var hasHEVC: Bool { VTIsHardwareDecodeSupported(kCMVideoCodecType_HEVC) }

  weak var registry: FlutterTextureRegistry?
  var textureId: Int64 = -1
  private let needKey: () -> Void
  var log: (String) -> Void = { _ in }
  private let queue = DispatchQueue(label: "mxpyrd.decoder")
  private var codec = 1
  private var width = 0
  private var height = 0
  private var dirty = true
  private var waitKey = true
  private var format: CMVideoFormatDescription?
  private var session: VTDecompressionSession?
  private let lock = NSLock()
  private var latest: CVPixelBuffer?
  private var pending = 0
  // Diagnostics: a 1 s window for the status bar, logged every 60 s on the decoder queue.
  private var statIn = 0
  private var statOut = 0
  private var statMs = 0.0
  private var statMax = 0.0
  private var statSince = CACurrentMediaTime()
  private var statRounds = 0
  // Last 1 s window, read by the status bar.
  private var infoOutFps = 0.0
  private var infoInFps = 0.0
  private var infoAvgMs = 0.0
  private var infoMaxMs = 0.0

  init(registry: FlutterTextureRegistry, needKey: @escaping () -> Void) {
    self.registry = registry
    self.needKey = needKey
  }

  func configure(codec: Int, width: Int, height: Int) {
    queue.async {
      self.codec = codec
      self.width = width
      self.height = height
      self.dirty = true
    }
  }

  func reset() { queue.async { self.dirty = true } }

  func invalidate() {
    queue.sync {
      if let s = session { VTDecompressionSessionInvalidate(s) }
      session = nil
    }
  }

  func push(_ data: Data, key: Bool) {
    lock.lock()
    pending += 1
    let backlog = pending
    lock.unlock()
    queue.async {
      self.lock.lock(); self.pending -= 1; self.lock.unlock()
      if backlog > 30 {
        self.dirty = true
        self.log("解码跟不上（积压 30 帧），丢弃并请求关键帧")
        self.needKey()
        return
      }
      self.decode(data, key: key)
      self.report()
    }
  }

  // MARK: FlutterTexture

  func copyPixelBuffer() -> Unmanaged<CVPixelBuffer>? {
    lock.lock()
    defer { lock.unlock() }
    guard let b = latest else { return nil }
    return Unmanaged.passRetained(b)
  }

  // MARK: decoding

  private func report() {
    let now = CACurrentMediaTime()
    guard now - statSince >= 1 else { return }
    let sec = now - statSince
    let avg = statOut > 0 ? statMs / Double(statOut) : 0
    lock.lock()
    infoInFps = Double(statIn) / sec
    infoOutFps = Double(statOut) / sec
    infoAvgMs = avg
    infoMaxMs = statMax
    lock.unlock()
    statRounds += 1
    if statRounds % 60 == 0 {
      log(String(format: "解码统计：收到 %.1f 帧/秒，出图 %.1f 帧/秒，解码平均 %.1f ms，最长 %.1f ms（%dx%d %@）",
                 infoInFps, infoOutFps, avg, statMax, width, height, codec == 2 ? "H.265" : "H.264"))
    }
    statIn = 0; statOut = 0; statMs = 0; statMax = 0; statSince = now
  }

  /// Decoder figures for the status bar (last 1 s window).
  func info() -> [String: Any] {
    lock.lock()
    defer { lock.unlock() }
    let stale = CACurrentMediaTime() - statSince > 3
    return [
      "name": "VideoToolbox",
      "hw": true,
      "codec": codec == 2 ? "H.265" : "H.264",
      "inFps": stale ? 0 : infoInFps,
      "outFps": stale ? 0 : infoOutFps,
      "avgMs": stale ? 0 : infoAvgMs,
      "maxMs": stale ? 0 : infoMaxMs,
    ]
  }

  private func decode(_ data: Data, key: Bool) {
    statIn += 1
    let t0 = CACurrentMediaTime()
    let nals = Self.splitNals(data)
    if dirty || session == nil {
      guard key else { waitKey = true; return }
      guard createSession(nals) else { needKey(); return }
      dirty = false
      waitKey = false
    }
    if waitKey {
      guard key else { return }
      waitKey = false
    }
    // Length-prefixed sample of the picture NALs (parameter sets dropped).
    var sample = Data()
    for n in nals {
      let t = nalType(n)
      if codec == 2 ? (32...34).contains(t) : (t == 7 || t == 8) { continue }
      var len = UInt32(n.count).bigEndian
      sample.append(Data(bytes: &len, count: 4))
      sample.append(n)
    }
    guard !sample.isEmpty, let fmt = format, let s = session else { return }

    var block: CMBlockBuffer?
    let count = sample.count
    guard CMBlockBufferCreateWithMemoryBlock(allocator: kCFAllocatorDefault, memoryBlock: nil, blockLength: count,
                                             blockAllocator: kCFAllocatorDefault, customBlockSource: nil, offsetToData: 0,
                                             dataLength: count, flags: kCMBlockBufferAssureMemoryNowFlag, blockBufferOut: &block) == noErr,
      let bb = block else { return }
    let copied = sample.withUnsafeBytes { raw in
      CMBlockBufferReplaceDataBytes(with: raw.baseAddress!, blockBuffer: bb, offsetIntoDestination: 0, dataLength: count)
    }
    guard copied == noErr else { return }
    var sb: CMSampleBuffer?
    var size = count
    guard CMSampleBufferCreateReady(allocator: kCFAllocatorDefault, dataBuffer: bb, formatDescription: fmt, sampleCount: 1,
                                    sampleTimingEntryCount: 0, sampleTimingArray: nil, sampleSizeEntryCount: 1,
                                    sampleSizeArray: &size, sampleBufferOut: &sb) == noErr, let sbuf = sb else { return }
    let st = VTDecompressionSessionDecodeFrame(s, sampleBuffer: sbuf, flags: [._1xRealTimePlayback], infoFlagsOut: nil) {
      [weak self] status, _, image, _, _ in
      guard let self = self else { return }
      if status != noErr || image == nil {
        self.queue.async {
          self.waitKey = true
          self.dirty = status == kVTInvalidSessionErr
        }
        self.needKey()
        return
      }
      let ms = (CACurrentMediaTime() - t0) * 1000
      self.lock.lock()
      self.latest = image
      self.lock.unlock()
      self.queue.async {
        self.statOut += 1
        self.statMs += ms
        if ms > self.statMax { self.statMax = ms }
      }
      if let r = self.registry { r.textureFrameAvailable(self.textureId) }
    }
    if st == kVTInvalidSessionErr {
      dirty = true
      needKey()
      return
    }
    // VideoToolbox may hold decoded pictures back for reordering when the
    // stream does not say it has no B-frames; push this one out now so the
    // picture is never a few frames late.
    VTDecompressionSessionFinishDelayedFrames(s)
  }

  private func nalType(_ n: Data) -> Int {
    guard let h = n.first else { return -1 }
    return codec == 2 ? Int((h >> 1) & 0x3f) : Int(h & 0x1f)
  }

  private func createSession(_ nals: [Data]) -> Bool {
    if let s = session { VTDecompressionSessionInvalidate(s) }
    session = nil
    format = nil
    var fmt: CMFormatDescription?
    var status: OSStatus
    if codec == 2 {
      let vps = nals.first { nalType($0) == 32 }, sps = nals.first { nalType($0) == 33 }, pps = nals.first { nalType($0) == 34 }
      guard let v = vps, let s = sps, let p = pps else { return false }
      status = withPointers([v, s, p]) { ptrs, sizes in
        CMVideoFormatDescriptionCreateFromHEVCParameterSets(allocator: kCFAllocatorDefault, parameterSetCount: 3,
                                                            parameterSetPointers: ptrs, parameterSetSizes: sizes,
                                                            nalUnitHeaderLength: 4, extensions: nil, formatDescriptionOut: &fmt)
      }
    } else {
      let sps = nals.first { nalType($0) == 7 }, pps = nals.first { nalType($0) == 8 }
      guard let s = sps, let p = pps else { return false }
      status = withPointers([s, p]) { ptrs, sizes in
        CMVideoFormatDescriptionCreateFromH264ParameterSets(allocator: kCFAllocatorDefault, parameterSetCount: 2,
                                                            parameterSetPointers: ptrs, parameterSetSizes: sizes,
                                                            nalUnitHeaderLength: 4, formatDescriptionOut: &fmt)
      }
    }
    guard status == noErr, let f = fmt else { return false }
    format = f
    let attrs: [CFString: Any] = [
      kCVPixelBufferPixelFormatTypeKey: kCVPixelFormatType_32BGRA,
      kCVPixelBufferIOSurfacePropertiesKey: [:] as [String: Any],
      kCVPixelBufferMetalCompatibilityKey: true,
    ]
    let spec: [CFString: Any] = [kVTVideoDecoderSpecification_EnableHardwareAcceleratedVideoDecoder: true]
    var s: VTDecompressionSession?
    let st = VTDecompressionSessionCreate(allocator: kCFAllocatorDefault, formatDescription: f,
                                          decoderSpecification: spec as CFDictionary,
                                          imageBufferAttributes: attrs as CFDictionary, outputCallback: nil,
                                          decompressionSessionOut: &s)
    guard st == noErr, let sess = s else { return false }
    VTSessionSetProperty(sess, key: kVTDecompressionPropertyKey_RealTime, value: kCFBooleanTrue)
    log("视频解码器：VideoToolbox（\(codec == 2 ? "H.265" : "H.264") \(width)x\(height)，系统硬件解码）")
    session = sess
    return true
  }

  private func withPointers(_ list: [Data],
                            _ body: (UnsafePointer<UnsafePointer<UInt8>>, UnsafePointer<Int>) -> OSStatus) -> OSStatus {
    let bufs = list.map { d -> UnsafeMutablePointer<UInt8> in
      let p = UnsafeMutablePointer<UInt8>.allocate(capacity: d.count)
      d.copyBytes(to: p, count: d.count)
      return p
    }
    defer { bufs.forEach { $0.deallocate() } }
    let ptrs = bufs.map { UnsafePointer($0) }
    let sizes = list.map { $0.count }
    return ptrs.withUnsafeBufferPointer { pp in
      sizes.withUnsafeBufferPointer { sp in body(pp.baseAddress!, sp.baseAddress!) }
    }
  }

  /// Splits Annex-B into NAL payloads (start codes removed).
  static func splitNals(_ d: Data) -> [Data] {
    let b = [UInt8](d)
    var out: [Data] = []
    var start = -1
    var i = 0
    while i + 3 <= b.count {
      if b[i] == 0 && b[i + 1] == 0 && (b[i + 2] == 1 || (i + 4 <= b.count && b[i + 2] == 0 && b[i + 3] == 1)) {
        let sc = b[i + 2] == 1 ? 3 : 4
        if start >= 0 && i > start { out.append(Data(b[start..<i])) }
        i += sc
        start = i
        continue
      }
      i += 1
    }
    if start >= 0 && start < b.count { out.append(Data(b[start...])) }
    return out
  }
}
