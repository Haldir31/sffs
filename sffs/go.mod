module sffs

go 1.27.1

require (
	github.com/hanwen/go-fuse/v2 v2.12.1
	github.com/jackc/pgx/v5 v5.11.0
	github.com/nwaples/rardecode/v2 v2.4.5
	github.com/ulikunitz/xz v0.5.18
	golang.org/x/text v0.29.0
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	golang.org/x/sys v0.28.0 // indirect
)

replace github.com/nwaples/rardecode/v2 => ./third_party/rardecode
