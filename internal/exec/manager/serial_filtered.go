package indexer

import (
	"context"

	"stake_indexer/constant"
	"stake_indexer/internal/component/redis"
	"stake_indexer/model"

	redis "github.com/go-redis/redis/v8"
)

func (manager *Manager) parseGetSpentStakeUtxoData(block *model.ProcessBlock) (valid bool) {
	valid = true
	if block == nil {
		return valid
	}

	pipe := rdb.RdbUtxoClient.Pipeline()
	defer pipe.Close()

	m := map[string]*redis.StringCmd{}
	needExec := false
	ctx := context.Background()
	for outpointKey := range block.SpentUtxoKeysMap {
		if data, ok := block.NewUtxoDataMap[outpointKey]; ok {
			delete(block.NewUtxoDataMap, outpointKey)
			if !manager.shouldTrackTxoData(data) {
				continue
			}
			block.SpentUtxoDataMap[outpointKey] = data
			continue
		}

		if data, ok := model.GlobalNewUtxoDataMap[outpointKey]; ok {
			delete(model.GlobalNewUtxoDataMap, outpointKey)
			if !manager.shouldTrackTxoData(data) {
				continue
			}
			block.SpentUtxoDataMap[outpointKey] = data
			manager.addTrackedAddressDelta(block, data, -int64(data.Satoshi))
			continue
		}

		needExec = true
		m[outpointKey] = pipe.Get(ctx, constant.GetUtxoKey(outpointKey))
	}

	if !needExec {
		return valid
	}

	_, err := pipe.Exec(ctx)
	if err != nil && err != redis.Nil {
		panic(err)
	}
	for outpointKey, v := range m {
		res, err := v.Result()
		if err == redis.Nil {
			// Stake indexer now stores stake-address UTXO only.
			continue
		} else if err != nil {
			panic(err)
		}

		d := &model.TxoData{}
		d.Unmarshal([]byte(res))
		if !manager.shouldTrackTxoData(d) {
			continue
		}

		block.SpentUtxoDataMap[outpointKey] = d
		model.GlobalSpentUtxoDataMap[outpointKey] = d
		model.GlobalDeleteUtxoKeysMap[outpointKey] = struct{}{}
		manager.addTrackedAddressDelta(block, d, -int64(d.Satoshi))
	}

	return valid
}

func (m *Manager) updateStakeUtxoInMap(block *model.ProcessBlock) {
	if block == nil {
		return
	}

	filteredNew := make(map[string]*model.TxoData, len(block.NewUtxoDataMap))
	for outpointKey, data := range block.NewUtxoDataMap {
		if !m.shouldTrackTxoData(data) {
			continue
		}
		filteredNew[outpointKey] = data
		model.GlobalNewUtxoDataMap[outpointKey] = data
		m.addTrackedAddressDelta(block, data, int64(data.Satoshi))
	}
	block.NewUtxoDataMap = filteredNew

	filteredSpent := make(map[string]*model.TxoData, len(block.SpentUtxoDataMap))
	for outpointKey, data := range block.SpentUtxoDataMap {
		if !m.shouldTrackTxoData(data) {
			continue
		}
		filteredSpent[outpointKey] = data
	}
	block.SpentUtxoDataMap = filteredSpent
}

func (m *Manager) shouldTrackTxoData(data *model.TxoData) bool {
	if data == nil {
		return false
	}
	address := m.addressFromInputScript(data.PkScript)
	if address == "" {
		return false
	}
	return m.shouldTrackStakeAddress(address)
}

func (m *Manager) addTrackedAddressDelta(block *model.ProcessBlock, data *model.TxoData, delta int64) {
	if data == nil || delta == 0 {
		return
	}

	address := m.addressFromInputScript(data.PkScript)
	if address == "" {
		return
	}
	if !m.shouldTrackStakeAddress(address) {
		return
	}

	model.GlobalAddressBalanceDeltaMap[address] += delta
	if model.GlobalAddressBalanceDeltaMap[address] == 0 {
		delete(model.GlobalAddressBalanceDeltaMap, address)
	}
	if block != nil {
		block.AddressBalanceDeltaMap[address] += delta
		if block.AddressBalanceDeltaMap[address] == 0 {
			delete(block.AddressBalanceDeltaMap, address)
		}
	}
}
