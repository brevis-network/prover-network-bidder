package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"math/rand"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/brevis-network/prover-network-bidder/client"
	"github.com/brevis-network/prover-network-bidder/client/serviceapi"
	"github.com/brevis-network/prover-network-bidder/config"
	"github.com/brevis-network/prover-network-bidder/dal"
	"github.com/brevis-network/prover-network-bidder/eth"
	"github.com/brevis-network/prover-network-bidder/onchain"
	"github.com/celer-network/goutils/log"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	"github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	solsha3 "github.com/miguelmota/go-solidity-sha3"
	"github.com/spf13/viper"
)

type Scheduler struct {
	*dal.DAL
	*onchain.ChainClient
	*client.ProverNetworkClient
	ruleConfig *config.RuleConfig
	// Bids sent but not seen mined within the wait, by request id; only scheduleBid touches it.
	pendingBids map[string]pendingBid
}

// pendingBid is a bid whose transaction was not seen mined in time. The next round settles it
// from the chain instead of bidding again: the market takes a second bid from the same prover,
// and every extra bid costs gas and shows on chain.
type pendingBid struct {
	fee, nonce *big.Int
	bidHash    common.Hash
	tx         common.Hash
}

func NewScheduler(db *dal.DAL, c *onchain.ChainClient, p *client.ProverNetworkClient) (*Scheduler, error) {
	var ruleConfig config.RuleConfig
	err := viper.UnmarshalKey(config.KeyRule, &ruleConfig)
	if err != nil {
		return nil, fmt.Errorf("UnmarshalKey err: %w", err)
	}
	return &Scheduler{db, c, p, &ruleConfig, map[string]pendingBid{}}, nil
}

func (s *Scheduler) Start() {
	go s.scheduleAppRegister()
	go s.scheduleBid()
	go s.scheduleReveal()
	go s.scheduleQueryBidResult()
	go s.scheduleProve()
	go s.scheduleQueryProvingResult()
	go s.scheduleSubmitProof()
	go s.scheduleRefund()
}

func (s *Scheduler) scheduleAppRegister() {
	for {
		time.Sleep(5 * time.Second)
		apps, err := s.FindNotRegisteredApps(context.Background())
		if err != nil {
			log.Errorf("FindNotRegisteredApps err: %s", err)
			continue
		}
		for _, app := range apps {
			// fetch binary from url, support http/file
			elf, err := DownloadFile(app.ImgUrl)
			if err != nil {
				log.Errorf("app %s, download %s err: %s", app.AppID, app.ImgUrl, err)
				// ignore any request failed to download file
				err = s.UpdateAppAsRegisterFailed(context.Background(), dal.UpdateAppAsRegisterFailedParams{
					AppID:         app.AppID,
					RegisterError: err.Error(),
				})
				if err != nil {
					log.Errorf("UpdateAppAsRegisterFailed %s err: %s", app.AppID, err)
				}
				continue
			}

			log.Infof("Start register app %s...", app.AppID)
			retAppId, err := s.RegisterApp("", elf)
			if err != nil {
				if strings.Contains(err.Error(), "app already exists") {
					log.Infoln(err)
					if !strings.Contains(err.Error(), app.AppID) {
						errMsg := fmt.Sprintf("request appId %s not match the calc one", app.AppID)
						log.Errorln(errMsg)
						err = s.UpdateAppAsRegisterFailed(context.Background(), dal.UpdateAppAsRegisterFailedParams{
							AppID:         app.AppID,
							RegisterError: errMsg,
						})
						if err != nil {
							log.Errorf("UpdateAppAsRegisterFailed %s err: %s", app.AppID, err)
						}
						continue
					} else {
						retAppId = app.AppID
					}
				} else {
					log.Errorf("RegisterApp %s err: %s", app.AppID, err)
					continue
				}
			}
			log.Infof("End register app %s", app.AppID)

			if retAppId != app.AppID {
				errMsg := fmt.Sprintf("calc appId %s does not match request appId %s", retAppId, app.AppID)
				log.Errorln(errMsg)
				err = s.UpdateAppAsRegisterFailed(context.Background(), dal.UpdateAppAsRegisterFailedParams{
					AppID:         app.AppID,
					RegisterError: errMsg,
				})
				if err != nil {
					log.Errorf("UpdateAppAsRegisterFailed %s err: %s", app.AppID, err)
				}
				continue
			}

			err = s.UpdateAppAsRegisterSuccess(context.Background(), app.AppID)
			if err != nil {
				log.Errorf("UpdateAppAsRegisterSuccess %s err: %s", app.AppID, err)
				continue
			}
		}
	}
}

func (s *Scheduler) scheduleBid() {
	for {
		time.Sleep(5 * time.Second)
		reqs, err := s.FindNotProcessedProofRequests(context.Background())
		if err != nil {
			log.Errorf("FindNotProcessedProofRequests err: %s", err)
			continue
		}
		for _, req := range reqs {
			// A bid of an earlier round whose tx was not seen mined: settle it from the chain first,
			// so that a slow tx does not turn into a second bid.
			if p, ok := s.pendingBids[req.ReqID]; ok {
				landed, pending := s.checkPendingBid(req.ReqID, p)
				if landed {
					delete(s.pendingBids, req.ReqID)
					log.Infof("Bid req %s tx %s landed", req.ReqID, p.tx.Hex())
					s.recordBid(req.ReqID, req.CreatedAt, p.fee, p.nonce)
					continue
				}
				if pending {
					continue
				}
				delete(s.pendingBids, req.ReqID)
				log.Warnf("Bid req %s tx %s did not land; bidding again if still in time", req.ReqID, p.tx.Hex())
			}

			if req.CreatedAt+int64(s.BiddingPhaseDuration)+int64(s.RevealPhaseDuration)+int64(s.ruleConfig.ProveMinDuration) > req.Deadline {
				log.Infof("req %s deadline %d too soon", req.ReqID, req.Deadline)
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			if req.CreatedAt+int64(s.BiddingPhaseDuration) <= time.Now().Unix() {
				log.Infof("req %s bidding phase ends", req.ReqID)
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			// The version picks the verifier the proof is submitted to: bid only where this
			// prover's proofs verify.
			reqState, err := s.Requests(nil, common.HexToHash(req.ReqID))
			if err != nil {
				log.Errorf("Requests req %s err: %s", req.ReqID, err)
				continue
			}
			if versions := s.ruleConfig.AcceptedVersions(); !slices.Contains(versions, reqState.Version) {
				log.Infof("req %s version %d is not one this prover bids on %v", req.ReqID, reqState.Version, versions)
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			vk := common.HexToHash(req.AppID)
			skip := false
			for _, b := range s.ruleConfig.VkBlacklist {
				if vk == common.HexToHash(b) {
					skip = true
					break
				}
			}
			if skip {
				log.Infof("req %s app %s is in blacklist", req.ReqID, req.AppID)
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			if len(s.ruleConfig.VkWhitelist) != 0 {
				skip := true
				for _, w := range s.ruleConfig.VkWhitelist {
					if vk == common.HexToHash(w) {
						skip = false
						break
					}
				}
				if skip {
					log.Infof("req %s app %s is not in whitelist", req.ReqID, req.AppID)
					err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
					if err != nil {
						log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
					}
					continue
				}
			}

			if req.InputData == "" {
				ok, err := checkInputSize(req.InputUrl, s.ruleConfig.MaxInputSize)
				if err != nil {
					log.Errorf("checkInputSize for req %s err: %s", req.ReqID, err)
					continue
				}
				if !ok { // input too large
					log.Infof("skip req %s due to input exceeds max size", req.ReqID)
					s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
					continue
				}
			}
			// TODO: get inputs from req.InputData or req.InputUrl
			inputs, err := retrieveInputs(req.InputData, req.InputUrl)
			if err != nil {
				log.Errorf("retrieveInputs for req %s err: %s", req.ReqID, err)
				if strings.Contains(err.Error(), "bad status code: 404") ||
					strings.Contains(err.Error(), "is empty") {
					err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
					if err != nil {
						log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
					}
				}
				continue
			}

			log.Infof("Start EstimateCost, app %s req %s", req.AppID, req.ReqID)
			proverGas, pvDigest, errCode, err := s.EstimateCost(req.AppID, inputs)
			log.Infof("End EstimateCost, app %s req %s", req.AppID, req.ReqID)
			if err != nil {
				log.Errorf("EstimateCost %s err: %s", req.ReqID, err)
				if errCode == serviceapi.ErrCode_INPUT_EXCEEDED || strings.Contains(err.Error(), "panic during cost estimation") {
					err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
					if err != nil {
						log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
					}
				} else if strings.Contains(err.Error(), "cannot find app") {
					err = s.ResetAppAsNotRegister(context.Background(), req.AppID)
					if err != nil {
						log.Errorf("ResetAppAsNotRegister %s err: %s", req.AppID, err)
					}
				}
				continue
			}
			if common.BytesToHash(pvDigest) != common.HexToHash(req.PublicValuesDigest) {
				log.Errorf("req %s pvDigest not match, %x vs %s", req.ReqID, pvDigest, req.PublicValuesDigest)
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			log.Infof("req %s prover gas %d", req.ReqID, proverGas)
			proverGasStr := strconv.FormatUint(proverGas, 10)
			proverGasInt, _ := big.NewInt(0).SetString(proverGasStr, 10)
			proverGasPrice, _ := big.NewInt(0).SetString(s.ruleConfig.ProverGasPrice, 0)
			myFee := big.NewInt(0).Mul(proverGasPrice, proverGasInt)
			myFee.Div(myFee, big.NewInt(1e12)) // s.ruleConfig.ProverGasPrice with a default 1e12 denominator
			if myFee.Sign() == 0 {
				myFee = big.NewInt(1) // at least 1
			}
			maxFee, _ := big.NewInt(0).SetString(s.ruleConfig.MaxFee, 0)

			if myFee.Cmp(maxFee) == 1 {
				log.Infof("req %s fee exceeds my rule, myFee %s, maxFee in rule %s", req.ReqID, myFee.String(), maxFee.String())
				err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
				if err != nil {
					log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
				}
				continue
			}

			// submit bid if pass rule
			nonce := big.NewInt(int64(rand.Uint64()))
			bidHash := solsha3.SoliditySHA3(
				[]string{"bytes32", "address", "uint256", "uint256"},
				[]interface{}{common.HexToHash(req.ReqID), common.HexToAddress(s.ProverEthAddr), myFee, nonce},
			)
			tx, _, err := onchain.TransactWaitSuccess(
				s.Client, s.TransactOpts,
				func(transactor bind.ContractTransactor, opts *bind.TransactOpts) (*ethtypes.Transaction, error) {
					return s.Bid(opts, common.HexToHash(req.ReqID), common.BytesToHash(bidHash))
				})
			if err != nil {
				if tx != nil && errors.Is(err, context.DeadlineExceeded) {
					log.Warnf("Bid req %s tx %s not mined yet; checking it next round", req.ReqID, tx.Hash().Hex())
					s.pendingBids[req.ReqID] = pendingBid{fee: myFee, nonce: nonce, bidHash: common.BytesToHash(bidHash), tx: tx.Hash()}
					continue
				}
				errString := err.Error()
				var jsonErr JsonError
				errJson, _ := json.Marshal(err)
				json.Unmarshal(errJson, &jsonErr)
				if jsonErr.Data != "" && jsonErr.Data != "0x" {
					errName, _ := ParseSolCustomErrorName(eth.IBrevisMarketABI, common.FromHex(jsonErr.Data))
					errString = errString + " - " + errName
				}
				log.Errorf("Bid req %s err: %s", req.ReqID, errString)

				abi, _ := eth.BrevisMarketMetaData.GetAbi()
				calldata, _ := abi.Pack("bid", common.HexToHash(req.ReqID), common.BytesToHash(bidHash))
				log.Infof("Bid req %s calldata: %x", req.ReqID, calldata)

				if jsonErr.Data != "" && jsonErr.Data != "0x" /*not satisfy contract requirement*/ {
					err = s.UpdateRequestAsProcessed(context.Background(), req.ReqID)
					if err != nil {
						log.Errorf("UpdateRequestAsProcessed %s err: %s", req.ReqID, err)
					}
				}
				continue
			}
			log.Infof("Bid req %s tx %s", req.ReqID, tx.Hash().Hex())
			s.recordBid(req.ReqID, req.CreatedAt, myFee, nonce)
		}
	}
}

// recordBid marks the request processed and keeps the bid for scheduleReveal.
func (s *Scheduler) recordBid(reqID string, createdAt int64, fee, nonce *big.Int) {
	err := s.UpdateRequestAsProcessed(context.Background(), reqID)
	if err != nil {
		log.Errorf("UpdateRequestAsProcessed %s err: %s", reqID, err)
	}

	shouldRevealAfter := createdAt + int64(s.BiddingPhaseDuration)
	shouldRevealBefore := shouldRevealAfter + int64(s.RevealPhaseDuration)
	err = s.AddBid(context.Background(), dal.AddBidParams{
		ReqID:              reqID,
		MyFee:              fee.String(),
		BidNonce:           nonce.String(),
		ShouldRevealAfter:  shouldRevealAfter,
		ShouldRevealBefore: shouldRevealBefore,
	})
	if err != nil {
		log.Errorf("AddBid %s err: %s", reqID, err)
	}
}

// checkPendingBid tells whether a pending bid landed (the market holds its bid hash) or its tx is
// still pending. Neither means the tx was dropped or failed, and the caller may bid again.
func (s *Scheduler) checkPendingBid(reqID string, p pendingBid) (landed, pending bool) {
	held, err := s.GetBidHash(nil, common.HexToHash(reqID), common.HexToAddress(s.ProverEthAddr))
	if err != nil {
		log.Errorf("GetBidHash req %s err: %s", reqID, err)
		return false, true // unknown: look again next round
	}
	if common.Hash(held) == p.bidHash {
		return true, false
	}
	_, isPending, err := s.TransactionByHash(context.Background(), p.tx)
	if errors.Is(err, ethereum.NotFound) {
		return false, false // dropped
	}
	if err != nil {
		log.Errorf("TransactionByHash %s err: %s", p.tx.Hex(), err)
		return false, true
	}
	if isPending {
		return false, true
	}
	// Mined after the GetBidHash call, or mined and failed: the receipt tells which.
	receipt, err := s.TransactionReceipt(context.Background(), p.tx)
	if err != nil {
		log.Errorf("TransactionReceipt %s err: %s", p.tx.Hex(), err)
		return false, true
	}
	return receipt.Status == ethtypes.ReceiptStatusSuccessful, false
}

// HEAD for content length, if larger than maxSize, return false
// otherwise return true. any http error will be false
// if maxSize is 0, return true, nil directly
func checkInputSize(inputUrl string, maxSize uint64) (bool, error) {
	if maxSize == 0 {
		return true, nil // 0 means no cap
	}
	resp, err := http.Head(inputUrl)
	if err != nil {
		return false, fmt.Errorf("http HEAD %s err: %w", inputUrl, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false, fmt.Errorf("http HEAD %s unexpected status code: %d", inputUrl, resp.StatusCode)
	}
	if resp.ContentLength > int64(maxSize) {
		return false, nil // too large
	}
	return true, nil
}

func retrieveInputs(inputData string, inputUrl string) ([]byte, error) {
	var inputs []byte
	if inputData != "" {
		inputs = common.Hex2Bytes(inputData)
	} else {
		// assume HTTP GET to downlaod
		inputFromFile, err := DownloadFile(inputUrl)
		if err != nil {
			return nil, err
		}
		inputs = inputFromFile
	}

	return inputs, nil
}

func (s *Scheduler) scheduleReveal() {
	for {
		time.Sleep(1 * time.Second)
		bids, err := s.FindToBeRevealedBid(context.Background(), time.Now().Unix())
		if err != nil {
			log.Errorf("FindToBeRevealedBid err: %s", err)
			continue
		}
		for _, bid := range bids {
			myFee, _ := big.NewInt(0).SetString(bid.MyFee, 0)
			nonce, _ := big.NewInt(0).SetString(bid.BidNonce, 0)
			tx, _, err := onchain.TransactWaitSuccess(
				s.Client, s.TransactOpts,
				func(transactor bind.ContractTransactor, opts *bind.TransactOpts) (*ethtypes.Transaction, error) {
					return s.Reveal(opts, common.HexToHash(bid.ReqID), myFee, nonce)
				})
			if err != nil {
				errString := err.Error()
				var jsonErr JsonError
				errJson, _ := json.Marshal(err)
				json.Unmarshal(errJson, &jsonErr)
				var errName string
				if jsonErr.Data != "" && jsonErr.Data != "0x" {
					errName, _ = ParseSolCustomErrorName(eth.IBrevisMarketABI, common.FromHex(jsonErr.Data))
					errString = errString + " - " + errName
				}
				log.Errorf("Reveal req %s err: %s", bid.ReqID, errString)

				if jsonErr.Data != "" && jsonErr.Data != "0x" &&
					errName != "MarketBiddingPhaseNotEnded" /*not satisfy contract requirement*/ {
					err = s.UpdateBidAsRevealed(context.Background(), bid.ReqID)
					if err != nil {
						log.Errorf("UpdateBidAsRevealed %s err: %s", bid.ReqID, err)
					}
				}
				continue
			}
			log.Infof("Reveal req %s tx %s", bid.ReqID, tx.Hash().Hex())
			err = s.UpdateBidAsRevealed(context.Background(), bid.ReqID)
			if err != nil {
				log.Errorf("UpdateBidAsRevealed %s err: %s", bid.ReqID, err)
			}
		}
	}
}

type BidResult string

const (
	Success BidResult = "success"
	Fail    BidResult = "fail"
)

func (s *Scheduler) scheduleQueryBidResult() {
	for {
		time.Sleep(5 * time.Second)
		bids, err := s.FindBidsWithoutResult(context.Background(), time.Now().Unix())
		if err != nil {
			log.Errorf("FindBidsWithoutResult err: %s", err)
			continue
		}
		for _, bid := range bids {
			reqState, err := s.Requests(nil, common.HexToHash(bid.ReqID))
			if err != nil {
				log.Errorf("Requests req %s err: %s", bid.ReqID, err)
				continue
			}

			result := Fail
			if reqState.Winner.Prover == common.HexToAddress(s.ProverEthAddr) {
				result = Success
			}
			err = s.UpdateBidResult(context.Background(), dal.UpdateBidResultParams{
				BidResult: string(result),
				ReqID:     bid.ReqID,
			})
			if err != nil {
				log.Errorf("UpdateBidResult %s err: %s", bid.ReqID, err)
			}
		}
	}
}

type ProofState string

const (
	Init      ProofState = "init"
	Generated ProofState = "generated"
	Submitted ProofState = "submitted"
)

func (s *Scheduler) scheduleProve() {
	for {
		time.Sleep(5 * time.Second)
		bids, err := s.FindToBeProvedBids(context.Background(), time.Now().Unix())
		if err != nil {
			log.Errorf("FindToBeProvedBids err: %s", err)
			continue
		}
		for _, bid := range bids {
			// TODO: get inputs from bid.InputData or bid.InputUrl
			inputs, err := retrieveInputs(bid.InputData, bid.InputUrl)
			if err != nil {
				log.Errorf("retrieveInputs for req %s err: %s", bid.ReqID, err)
				continue
			}

			err = s.ProveTask(bid.AppID, bid.ReqID, inputs)
			if err != nil {
				log.Errorf("ProveTask %s err: %s", bid.ReqID, err)
				continue
			}
			err = s.UpdateBidProofTaskId(context.Background(), dal.UpdateBidProofTaskIdParams{
				ProofTaskID: bid.ReqID,
				ReqID:       bid.ReqID,
			}) // use reqId as proofTaskId
			if err != nil {
				log.Errorf("UpdateBidProofTaskId %s err: %s", bid.ReqID, err)
			}
		}
	}
}

func (s *Scheduler) scheduleQueryProvingResult() {
	for {
		time.Sleep(5 * time.Second)
		bids, err := s.FindBidsToQueryProvingResult(context.Background())
		if err != nil {
			log.Errorf("FindBidsToQueryProvingResult err: %s", err)
			continue
		}
		for _, bid := range bids {
			proof, err := s.GetProvingResult(bid.AppID, bid.ProofTaskID)
			if err != nil {
				log.Errorf("GetProvingResult %s err: %s", bid.ReqID, err)
				continue
			}
			if len(proof) == 0 {
				log.Infof("GetProvingResult %s proof not generated yet", bid.ReqID)
				continue
			}
			err = s.UpdateBidWithProof(context.Background(), dal.UpdateBidWithProofParams{
				Proof: common.Bytes2Hex(proof),
				ReqID: bid.ReqID,
			})
			if err != nil {
				log.Errorf("UpdateBidWithProof %s err: %s", bid.ReqID, err)
			}
		}
	}
}

func (s *Scheduler) scheduleSubmitProof() {
	for {
		time.Sleep(5 * time.Second)
		bids, err := s.FindBidsToSubmitProof(context.Background())
		if err != nil {
			log.Errorf("FindBidsToSubmitProof err: %s", err)
			continue
		}
		for _, bid := range bids {
			var proof [8]*big.Int
			proofBytes := common.Hex2Bytes(bid.Proof)
			if len(proofBytes) != 10*32 /*first 8 as proof and last 2 as inputs*/ {
				log.Errorf("invalid proof length, reqId %s", bid.ReqID)
				continue
			}
			for i := 0; i < 8; i++ /*first 8 needed only*/ {
				proof[i] = big.NewInt(0).SetBytes(proofBytes[32*i : 32*(i+1)])
			}
			tx, _, err := onchain.TransactWaitSuccess(
				s.Client, s.TransactOpts,
				func(transactor bind.ContractTransactor, opts *bind.TransactOpts) (*ethtypes.Transaction, error) {
					return s.SubmitProof(opts, common.HexToHash(bid.ReqID), proof)
				})
			if err != nil {
				errString := err.Error()
				var jsonErr JsonError
				errJson, _ := json.Marshal(err)
				json.Unmarshal(errJson, &jsonErr)
				var errName string
				if jsonErr.Data != "" && jsonErr.Data != "0x" {
					errName, _ = ParseSolCustomErrorName(eth.IBrevisMarketABI, common.FromHex(jsonErr.Data))
					errString = errString + " - " + errName
				}
				log.Errorf("SubmitProof req %s err: %s", bid.ReqID, errString)

				if errName == "MarketDeadlinePassed" || errName == "MarketInvalidRequestStatus" || strings.Contains(errString, "tx failed") {
					err = s.UpdateBidAsProofSubmitted(context.Background(), dal.UpdateBidAsProofSubmittedParams{
						ProofSubmitTx: "",
						ReqID:         bid.ReqID,
					})
					if err != nil {
						log.Errorf("UpdateBidAsProofSubmitted %s err: %s", bid.ReqID, err)
					}
				}
				continue
			}
			log.Infof("SubmitProof req %s tx %s", bid.ReqID, tx.Hash().Hex())
			err = s.UpdateBidAsProofSubmitted(context.Background(), dal.UpdateBidAsProofSubmittedParams{
				ProofSubmitTx: tx.Hash().Hex(),
				ReqID:         bid.ReqID,
			})
			if err != nil {
				log.Errorf("UpdateBidAsProofSubmitted %s err: %s", bid.ReqID, err)
			}
		}
	}
}

func (s *Scheduler) scheduleRefund() {
	for {
		time.Sleep(5 * time.Minute)
		bids, err := s.FindBidsToRefund(context.Background())
		if err != nil {
			log.Errorf("FindBidsToRefund err: %s", err)
			continue
		}
		for _, bid := range bids {
			tx, _, err := onchain.TransactWaitSuccess(
				s.Client, s.TransactOpts,
				func(transactor bind.ContractTransactor, opts *bind.TransactOpts) (*ethtypes.Transaction, error) {
					return s.Refund(opts, common.HexToHash(bid.ReqID))
				})
			if err != nil {
				errString := err.Error()
				var jsonErr JsonError
				errJson, _ := json.Marshal(err)
				json.Unmarshal(errJson, &jsonErr)
				var errName string
				if jsonErr.Data != "" && jsonErr.Data != "0x" {
					errName, _ = ParseSolCustomErrorName(eth.IBrevisMarketABI, common.FromHex(jsonErr.Data))
					errString = errString + " - " + errName
				}
				log.Errorf("Refund req %s err: %s", bid.ReqID, errString)

				if errName == "MarketInvalidRequestStatus" {
					err = s.UpdateBidAsRefunded(context.Background(), bid.ReqID)
					if err != nil {
						log.Errorf("UpdateBidAsRefunded %s err: %s", bid.ReqID, err)
					}
				}
				continue
			}
			log.Infof("Refund req %s tx %s", bid.ReqID, tx.Hash().Hex())
			err = s.UpdateBidAsRefunded(context.Background(), bid.ReqID)
			if err != nil {
				log.Errorf("UpdateBidAsRefunded %s err: %s", bid.ReqID, err)
			}
		}
	}
}
