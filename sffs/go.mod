module sffs

go 1.27.1

require (
	github.com/Cycl0o0/OpenDeezer/v3 v3.1.4
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/jackc/pgx/v5 v5.11.0
	github.com/nwaples/rardecode/v2 v2.4.5
	github.com/ulikunitz/xz v0.5.18
	golang.org/x/sys v0.46.0
	golang.org/x/text v0.38.0
)

require (
	github.com/bogem/id3v2/v2 v2.1.4 // indirect
	github.com/go-flac/flacpicture v0.3.0 // indirect
	github.com/go-flac/flacvorbis v0.2.0 // indirect
	github.com/go-flac/go-flac v1.0.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	golang.org/x/crypto v0.53.0 // indirect
)

replace github.com/nwaples/rardecode/v2 => ./third_party/rardecode
