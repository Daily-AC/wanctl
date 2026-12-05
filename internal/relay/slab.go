package relay

import "wanctl/internal/relay/slabpool"

type (
	bufSlab    = slabpool.Slab
	dataChunk  = slabpool.Chunk
	chunkBatch = slabpool.Batch
)

var uploadSlabs = slabpool.NewPool(4<<10, 64<<10, 256<<10, int(maxUploadBytes))

func getUploadSlab(n int) *bufSlab { return uploadSlabs.Get(n) }
