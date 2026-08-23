package limbo

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/RoselleMC/authman/limbo"
	"github.com/RoselleMC/authman/limbo/internal/protocol/wire"
)

func TestDimensionTypeRegistryIncludesEnderDragonFightFlag(t *testing.T) {
	registry := dimensionTypeRegistry766(limbgo.DimensionPreset(limbgo.DimensionOverworld, 256))
	if len(registry.Entries) != 1 {
		t.Fatalf("dimension registry entries = %d, want 1", len(registry.Entries))
	}
	if !bytes.Contains(registry.Entries[0].Value, []byte("has_ender_dragon_fight")) {
		t.Fatalf("dimension registry missing has_ender_dragon_fight")
	}
}

func TestEndDimensionProfileEnablesEnderDragonFight(t *testing.T) {
	profile := dimensionProtocolProfile(limbgo.DimensionEnd)
	if !profile.hasEnderDragonFight {
		t.Fatalf("end dimension profile hasEnderDragonFight = false")
	}
}

func TestProtocols775And776DefaultWorldChunkContainsSpawnBedrock(t *testing.T) {
	protocols, err := DefaultModernProtocols()
	if err != nil {
		t.Fatalf("load modern protocols: %v", err)
	}
	for _, protocol := range []int32{protocol775, protocol776} {
		t.Run(fmt.Sprintf("protocol_%d", protocol), func(t *testing.T) {
			cfg, ok := protocols.configFor(protocol)
			if !ok {
				t.Fatalf("missing protocol %d config", protocol)
			}
			if !cfg.chunkFixedPalettedStorage {
				t.Fatalf("protocol %d chunkFixedPalettedStorage = false", protocol)
			}
			if cfg.chunkSectionFluidCount {
				t.Fatalf("protocol %d chunkSectionFluidCount = true", protocol)
			}

			world := limbgo.DefaultWorld("default")
			chunk, ok := world.Chunk(0, 0)
			if !ok {
				t.Fatalf("default world missing chunk 0,0")
			}
			var packet bytes.Buffer
			_ = wire.WriteInt(&packet, 0)
			_ = wire.WriteInt(&packet, 0)
			writeHeightmapsArrayModern(&packet)
			chunkData := encodeChunkDataModern(world, chunk, cfg)
			_ = wire.WriteVarInt(&packet, int32(len(chunkData)))
			packet.Write(chunkData)
			_ = wire.WriteVarInt(&packet, 0)

			want := blockStateForProtocol(cfg.dataProtocolID(), world.BlockPalette(), 1)
			assertChunkBlockModern(t, packet.Bytes(), true, false, false, true, int(limbgo.DefaultBedrockY/16), 0, want)
		})
	}
}
