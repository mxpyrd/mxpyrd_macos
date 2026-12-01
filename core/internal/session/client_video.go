package session

// Video decoding on the viewer side, see host_video.go for the host half.

import "time"

// videoMaxDecodeErrors is how many decode failures in a row make the viewer
// give up on video and ask the host for JPEG.
const videoMaxDecodeErrors = 5

// announceCodecs tells the host which video codecs this viewer decodes.
func (c *Client) announceCodecs() {
	if c.opts.Video == nil {
		return
	}
	mask, pref := ParseCodecPref(c.opts.Codec)
	if mask == 0 {
		c.logf("视频解码：已设置为 JPEG，不使用 H.264/H.265")
		return
	}
	caps := c.opts.Video.DecoderCaps() & mask
	if caps == 0 {
		c.logf("视频解码：本机没有可用的 H.264/H.265 解码器，使用 JPEG")
		return
	}
	c.logf("视频解码：本机可解码 %s，已通知被控端", CodecCapsString(caps))
	c.enqueueImportant(MsgCodecCaps, encodeCodecCaps(caps, pref))
}

// giveUpVideo closes the decoder and asks the host to return to JPEG.
func (c *Client) giveUpVideo(reason string) {
	c.logf("视频解码不可用，回退 JPEG：%s", reason)
	c.closeVideo()
	c.videoOff = true
	c.enqueueImportant(MsgCodecCaps, encodeCodecCaps(0, CodecJPEG))
}

func (c *Client) closeVideo() {
	if c.vdec != nil {
		c.vdec.Close()
		c.vdec = nil
	}
	c.statsMu.Lock()
	c.decName, c.decHW = "", false
	c.statsMu.Unlock()
}

func (c *Client) handleCodecInfo(payload []byte) {
	ci, err := decodeCodecInfo(payload)
	if err != nil {
		return
	}
	if ci.Codec == CodecJPEG {
		c.logf("被控端画面编码：JPEG")
		c.closeVideo()
		return
	}
	c.logf("被控端画面编码：%s（%s编码器「%s」）", CodecName(ci.Codec), hwLabel(ci.Hardware), ci.Name)
}

func (c *Client) handleVideo(payload []byte) {
	if c.opts.Video == nil || c.videoOff {
		return
	}
	v, err := decodeVideo(payload)
	if err != nil {
		return
	}

	if c.vdec == nil || c.vdecCodec != v.Codec {
		c.closeVideo()
		dec, err := c.opts.Video.NewDecoder(v.Codec, v.Width, v.Height)
		if err != nil {
			c.giveUpVideo("无法创建 " + CodecName(v.Codec) + " 解码器：" + err.Error())
			return
		}
		c.vdec, c.vdecCodec = dec, v.Codec
		c.statsMu.Lock()
		c.decName, c.decHW = dec.Name(), dec.Hardware()
		c.statsMu.Unlock()
		c.waitKey = true
		c.decErrs = 0
		c.logf("视频解码：%s，%s解码器「%s」", CodecName(v.Codec), hwLabel(dec.Hardware()), dec.Name())
	}

	if c.waitKey {
		if !v.Key {
			// A delta frame without its reference would only draw garbage.
			return
		}
		c.waitKey = false
		c.rfiWait = false
	}
	recovering := false
	if c.rfiWait && (v.Key || v.Recovery) {
		recovering = !v.Key
		c.rfiRecovered(v.Key)
	}
	// While waiting for the recovery frame, frames are still decoded (the
	// decoder's reference buffer must follow the host's) but not shown:
	// they may reference the lost frame.
	hidden := c.rfiWait

	if c.frame == nil || c.frame.Width != v.Width || c.frame.Height != v.Height {
		c.frame = &Bitmap{Width: v.Width, Height: v.Height, BGRA: make([]byte, v.Width*v.Height*4)}
	}
	decStart := time.Now()
	got, err := c.vdec.Decode(v.Data, c.frame)
	c.decTimer.add(time.Since(decStart))
	if err != nil {
		c.decErrs++
		if c.decErrs >= videoMaxDecodeErrors {
			c.giveUpVideo(err.Error())
			return
		}
		if c.decErrs == 1 {
			c.logf("视频解码失败: %v，请求关键帧", err)
		}
		c.waitKey = true
		c.rfiWait = false
		c.requestKey()
		return
	}
	c.decErrs = 0
	c.bytes.Add(uint64(len(payload)))
	if !got && recovering {
		// FFmpeg loses the picture order when the lost frames span the
		// encoder's frame_num wrap and then holds pictures back; a
		// keyframe resets it (see rfi_windows_test.go).
		c.rfiTimeouts++
		c.waitKey = true
		c.requestKeyThrottled()
		return
	}
	if !got || hidden {
		return
	}
	c.frames.Add(1)
	c.statsMu.Lock()
	c.width, c.height = v.Width, v.Height
	c.statsMu.Unlock()
	if c.opts.OnFrame != nil {
		c.opts.OnFrame(c.frame, nil)
	}
}
