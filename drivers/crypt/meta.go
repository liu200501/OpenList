package crypt

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	FileNameEnc string `json:"filename_encryption" type:"select" required:"true" options:"off,standard,obfuscate" default:"off"`
	DirNameEnc  string `json:"directory_name_encryption" type:"select" required:"true" options:"false,true" default:"false"`
	RemotePath  string `json:"remote_path" required:"true" help:"存放加密数据的远端目录"`

	Password         string `json:"password" required:"true" confidential:"true" help:"主密码"`
	Salt             string `json:"salt" confidential:"true"  help:"如果不了解盐值，可把它当作第二个密码。可选，但建议使用"`
	EncryptedSuffix  string `json:"encrypted_suffix" required:"true" default:".bin" help:"仅供高级用户使用！加密文件将使用此后缀"`
	FileNameEncoding string `json:"filename_encoding" type:"select" required:"true" options:"base64,base32,base32768" default:"base64" help:"仅供高级用户使用！"`

	Thumbnail bool `json:"thumbnail" required:"true" default:"false" help:"启用缩略图（缩略图需预先生成在 .thumbnails 目录下）"`

	// DisableVideoThumbnailAutoGen 控制视频 webp 缺失时是否自动生成。
	// 用「禁用」语义：老配置的 addition JSON 没有这个 key 时为 false，
	// 即默认开启自动生成，升级后行为平滑。
	DisableVideoThumbnailAutoGen bool `json:"disable_video_thumbnail_auto_gen" default:"false" help:"关闭视频缩略图自动生成：webp 缺失时不再调用 ffmpeg 生成，只使用 .thumbnails 下已有的 webp"`

	// VideoThumbnailPos 取帧位置：纯数字表示第 N 秒，"N%" 表示视频时长的 N%。
	// 只影响首次生成：已存在的 webp 不会被覆盖。
	VideoThumbnailPos string `json:"video_thumbnail_pos" default:"20%" help:"视频缩略图取帧位置：数字为第 N 秒，如 5；N% 为视频时长的百分比，如 20%。webp 缺失时自动生成，已存在不覆盖"`

	// FolderThumbnail 让文件夹图标直接显示「文件夹内按名称排序的第一张图片」。
	// 与 Thumbnail 相互独立：关闭 Thumbnail 时文件夹封面依然生效，只是不读预生成 webp。
	FolderThumbnail bool `json:"folder_thumbnail" required:"false" default:"false" help:"用文件夹内第一张图片作为文件夹缩略图（每个子文件夹额外列一次目录并探测预生成缩略图；单次列目录最多处理 50 个文件夹）"`

	// AutoImageThumbnail 网格模式下为图片临时生成缩略图，不写入 .thumbnails。
	AutoImageThumbnail bool `json:"auto_image_thumbnail" default:"false" required:"false" help:"网格模式下为图片临时生成缩略图（不写入 .thumbnails）"`
	ImageThumbWidth    int  `json:"image_thumb_width" default:"256" required:"false" help:"临时图片缩略图宽度（像素），高度按比例缩放；<=0 时用 256"`

	// 用「禁用」而不是「启用」：老配置的 addition JSON 里没有这个 key，
	// 反序列化后为 false，正好保持原有的「支持暂停」行为。
	DisableResumable bool `json:"disable_resumable_upload" default:"false" help:"关闭上传的暂停/继续：不再把密文预先写入临时目录，上传中断后必须从头开始"`

	ShowHidden bool `json:"show_hidden"  default:"true" required:"false" help:"显示隐藏的目录与文件"`

	// 后台全量扫描，生成完整的「明文 ↔ 密文」索引（不必逐层浏览）。
	// 打开后每次存储加载会在后台遍历整棵目录树；大容量存储会持续较久。
	NameMapScan bool `json:"name_map_scan" default:"true" required:"false" help:"启动时在后台建立完整的明文/密文名称对照索引（大容量存储会较慢）"`
}

var config = driver.Config{
	Name:        "Crypt",
	LocalSort:   true,
	OnlyProxy:   true,
	NoCache:     true,
	DefaultRoot: "/",
	NoLinkURL:   true,
	CheckStatus: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &Crypt{}
	})
}
