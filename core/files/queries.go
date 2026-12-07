package files

import (
	"context"
	"fmt"

	"github.com/anyproto/anytype-heart/core/domain"
	"github.com/anyproto/anytype-heart/core/files/fileobject/filemodels"
	"github.com/anyproto/anytype-heart/pkg/lib/bundle"
	"github.com/anyproto/anytype-heart/pkg/lib/database"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/model"
	"github.com/anyproto/anytype-heart/pkg/lib/pb/storage"
	"github.com/anyproto/anytype-heart/util/pbtypes"
)

type existingFile struct {
	fileId   domain.FileId
	variants []*storage.FileInfo
}

func collectKeysFromVariants(variants []*storage.FileInfo) map[string]string {
	keys := map[string]string{}
	for _, variant := range variants {
		keys[variant.Path] = variant.Key
	}
	return keys
}

func (s *service) getFileVariantBySourceChecksum(ctx context.Context, mill string, sourceChecksum string, options string) (*existingFile, error) {
	rec, err := s.objectStore.QueryCrossSpaceFirst(ctx, database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyFileVariantMills,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(mill),
			},
			{
				RelationKey: bundle.RelationKeyFileSourceChecksum,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(sourceChecksum),
			},
			{
				RelationKey: bundle.RelationKeyFileVariantOptions,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(options),
			},
			{
				// A deleted file's blocks may be gone from the node, so its
				// DAG must not be reused
				RelationKey: bundle.RelationKeyIsDeleted,
				Condition:   model.BlockContentDataviewFilter_NotEqual,
				Value:       domain.Bool(true),
			},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("query file by source checksum: %w", err)
	}
	if rec == nil {
		return nil, fmt.Errorf("variant not found")
	}

	variants, err := filemodels.GetFileInfosFromDetails(rec.Details)
	for _, info := range variants {
		if info.Path == filemodels.OriginalImagePath {
			if pbtypes.GetInt64(info.Meta, "height") == 0 {
				// we had a bug when we were not saving height for reused images
				// as it is a rare case lets make it simple and just avoid reusing this files
				return nil, fmt.Errorf("not reusing file without height")
			} else {
				break
			}
		}
	}

	if err != nil {
		return nil, fmt.Errorf("get file info from details: %w", err)
	}
	return &existingFile{
		fileId:   domain.FileId(rec.Details.GetString(bundle.RelationKeyFileId)),
		variants: variants,
	}, nil
}

func (s *service) getFileVariantByChecksum(ctx context.Context, mill string, variantChecksum string) (*existingFile, *storage.FileInfo, error) {
	rec, err := s.objectStore.QueryCrossSpaceFirst(ctx, database.Query{
		Filters: []database.FilterRequest{
			{
				RelationKey: bundle.RelationKeyFileVariantMills,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(mill),
			},
			{
				RelationKey: bundle.RelationKeyFileVariantChecksums,
				Condition:   model.BlockContentDataviewFilter_Equal,
				Value:       domain.String(variantChecksum),
			},
			{
				// A deleted file's blocks may be gone from the node, so its
				// DAG must not be reused
				RelationKey: bundle.RelationKeyIsDeleted,
				Condition:   model.BlockContentDataviewFilter_NotEqual,
				Value:       domain.Bool(true),
			},
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("query file by variant checksum: %w", err)
	}
	if rec == nil {
		return nil, nil, fmt.Errorf("variant not found")
	}

	variants, err := filemodels.GetFileInfosFromDetails(rec.Details)
	if err != nil {
		return nil, nil, fmt.Errorf("get file info from details: %w", err)
	}
	for _, info := range variants {
		if info.Mill == mill && info.Checksum == variantChecksum {
			return &existingFile{
				fileId:   domain.FileId(rec.Details.GetString(bundle.RelationKeyFileId)),
				variants: variants,
			}, info, nil
		}
	}
	// Should never happen
	return nil, nil, fmt.Errorf("variant with specified mill not found")
}
