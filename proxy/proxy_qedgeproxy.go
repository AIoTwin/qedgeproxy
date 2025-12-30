package proxy

import (
	"fmt"
	"log"
	"math"
	"os"
	"strconv"
	"sync"
	"time"
)

// QEdgeProxy selects instances based on QoS probability and latest instance usage
type QEdgeProxy struct {
	infrastructure          *Infrastructure
	poolUpdateInterval      time.Duration
	qosPools                map[string]*QosPoolWeights
	latencies               map[string][]LatencyRecord
	processingLatencies     map[string][]LatencyRecord
	qosProbabilityThreshold float64
	explorationDecay        float64
	scoreSmoothing          float64
	cooldowns               map[string]time.Time
	errorCounts             map[string]int
	cooldownErrorThreshold  int64
	cooldownDuration        time.Duration
}

type QosPoolWeights struct {
	qosPool         *WeightedRoundRobin[string]
	explorationRate float64
	step            int32
	qosSuccessRate  float64
	mutex           sync.Mutex
}

// NewQEdgeProxy creates a new instance of QEdgeProxy
func NewQEdgeProxy(infrastructure *Infrastructure) *QEdgeProxy {
	updateInterval, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_UPDATE_INTERVAL"), 10, 64)
	poolUpdateInterval := time.Duration(updateInterval) * time.Second
	qosProbabilityThreshold, _ := strconv.ParseFloat(os.Getenv("QEDGEPROXY_THRESHOLD"), 64)
	explorationDecay, _ := strconv.ParseFloat(os.Getenv("QEDGEPROXY_EXPLORATION_DECAY"), 64)
	scoreSmoothing, _ := strconv.ParseFloat(os.Getenv("QEDGEPROXY_SCORE_SMOOTHING"), 64)
	cooldownErrorThreshold, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_COOLDOWN_THRESHOLD"), 10, 64)
	cooldownDuration, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_COOLDOWN"), 10, 64)

	proxy := &QEdgeProxy{
		infrastructure:          infrastructure,
		poolUpdateInterval:      poolUpdateInterval,
		qosPools:                map[string]*QosPoolWeights{},
		latencies:               make(map[string][]LatencyRecord),
		processingLatencies:     make(map[string][]LatencyRecord),
		qosProbabilityThreshold: qosProbabilityThreshold,
		explorationDecay:        explorationDecay,
		scoreSmoothing:          scoreSmoothing,
		cooldowns:               make(map[string]time.Time),
		errorCounts:             make(map[string]int),
		cooldownErrorThreshold:  cooldownErrorThreshold,
		cooldownDuration:        time.Duration(cooldownDuration) * time.Second,
	}

	return proxy
}

func (proxy *QEdgeProxy) startQoSPoolUpdater() {
	time.Sleep(10 * time.Second)

	nextTick := alignToNextInterval(proxy.poolUpdateInterval)
	fmt.Printf("Aligning... will start at %s\n", nextTick.Format("15:04:05"))
	waitUntil(nextTick)

	// Start synchronized ticker
	ticker := time.NewTicker(proxy.poolUpdateInterval)
	defer ticker.Stop()

	for {
		<-ticker.C
		proxy.updateQoSPools()
	}
}

// selectServiceInstance chooses an instance based on exploration or probability-based selection
func (proxy *QEdgeProxy) selectServiceInstance(service *Service) *ServiceInstance {
	qosPool, exists := proxy.qosPools[service.Name]
	if !exists {
		qosPool = proxy.initQoSPool(service)
		if qosPool == nil {
			return nil
		}

		proxy.qosPools[service.Name] = qosPool

		go proxy.startQoSPoolUpdater()
	}

	qosPool.mutex.Lock()
	defer qosPool.mutex.Unlock()

	selectedInstanceId := qosPool.qosPool.Next()

	return getInstanceById(service.Instances, selectedInstanceId)
}

// storeLatency updates latency records and handles failures
func (proxy *QEdgeProxy) storeLatency(service *Service, instance *ServiceInstance, latency int) {
	qosPool := proxy.qosPools[service.Name]
	qosPool.mutex.Lock()
	defer qosPool.mutex.Unlock()

	timestamp := time.Now()

	// store overall latency
	instanceLatencies := proxy.latencies[instance.Id]
	instanceLatencies = append(instanceLatencies, LatencyRecord{Timestamp: timestamp, Latency: latency})
	proxy.latencies[instance.Id] = instanceLatencies

	// store processing latency
	networkLatency := proxy.infrastructure.NodeLatencies[instance.HostNodeId]
	processingLatency := latency - int(networkLatency)
	if processingLatency < 0 {
		processingLatency = 0
	}
	instanceProcessingLatencies := proxy.processingLatencies[instance.Id]
	instanceProcessingLatencies = append(instanceProcessingLatencies, LatencyRecord{Timestamp: timestamp, Latency: processingLatency})
	proxy.processingLatencies[instance.Id] = instanceProcessingLatencies

	if latency > int(service.MaxLatency) {
		proxy.errorCounts[instance.Id]++
		if proxy.errorCounts[instance.Id] >= int(proxy.cooldownErrorThreshold) {
			proxy.cooldowns[instance.Id] = timestamp.Add(proxy.cooldownDuration)
			log.Printf("Instance %s sent to cooldown due to repeated failures.", instance.Id)
			proxy.errorCounts[instance.Id] = 0
			// Remove from QoS pool if in cooldown
			qosPool, exists := proxy.qosPools[service.Name]
			if exists {
				poolItems := qosPool.qosPool.GetItems()
				poolWeights := qosPool.qosPool.GetWeights()
				for i, item := range poolItems {
					if item == instance.Id {
						poolWeights[i] = 0.0
						qosPool.qosPool.SetWeights(normalizeWeights(poolWeights))
						break
					}
				}
			}
		}
	} else {
		proxy.errorCounts[instance.Id] = 0
	}
}

// handleInstanceAdded initializes a new instance in the proxy
func (proxy *QEdgeProxy) handleInstanceAdded(serviceName string, instance *ServiceInstance) {
	qosPool, exists := proxy.qosPools[serviceName]
	if exists {
		qosPool.mutex.Lock()
		defer qosPool.mutex.Unlock()

		service := proxy.infrastructure.Services[serviceName]
		bestExpectedLatency := math.MaxFloat32
		for _, instance := range service.Instances {
			lats := proxy.processingLatencies[instance.Id]
			if len(lats) == 0 {
				log.Printf("Step %d. No processing latencies for instance %s in service %s",
					qosPool.step, instance.Id, service.Name)
				continue
			}
			percentileLatency := getLatencyRecordsPercentile(lats, proxy.qosProbabilityThreshold*100)
			if percentileLatency < bestExpectedLatency {
				bestExpectedLatency = percentileLatency
			}
		}

		log.Printf("Best expected processing latency for service %s: %.2f", serviceName, bestExpectedLatency)

		netLat := proxy.infrastructure.NodeLatencies[instance.HostNodeId]
		if netLat+int64(bestExpectedLatency) <= service.MaxLatency {
			qosPool.qosPool.Add(instance.Id, 0.0)
			log.Printf("Added instance %s to global QoS pool of service %s (instance added)", instance.Id, serviceName)
		}
	}
}

// handleInstanceRemoved removes an instance from tracking
func (proxy *QEdgeProxy) handleInstanceRemoved(serviceName string, instanceId string) {
	delete(proxy.latencies, instanceId)
	delete(proxy.processingLatencies, instanceId)
	delete(proxy.cooldowns, instanceId)
	qosPool := proxy.qosPools[serviceName]
	if qosPool != nil {
		qosPool.mutex.Lock()
		defer qosPool.mutex.Unlock()
		if qosPool.qosPool.ContainsItem(instanceId) {
			qosPool.qosPool.Remove(instanceId)
			log.Printf("Removed instance %s from global QoS pool of service %s (instance removed)", instanceId, serviceName)
			weights := qosPool.qosPool.GetWeights()
			weightsNormalized := normalizeWeights(weights)
			qosPool.qosPool.SetWeights(weightsNormalized)
			log.Printf("Updated global QoS pool for service %s after removal:\n\t%s",
				serviceName, printQosPool(qosPool.qosPool))
		}
	}
}

func (proxy *QEdgeProxy) initQoSPool(service *Service) *QosPoolWeights {
	filteredInstances := []string{}
	for _, instance := range service.Instances {
		networkLatency := proxy.infrastructure.NodeLatencies[instance.HostNodeId]
		if networkLatency > service.MaxLatency {
			log.Printf("Instance %s in service %s has network latency %d, which exceeds max latency %d. Skipping.", instance.Id, service.Name, networkLatency, service.MaxLatency)
			continue
		}
		filteredInstances = append(filteredInstances, instance.Id)
	}
	if len(filteredInstances) == 0 {
		return nil
	}

	weights := make([]float64, len(filteredInstances))
	for i := range filteredInstances {
		weights[i] = 1.0 / float64(len(filteredInstances))
	}

	qosPool := &QosPoolWeights{
		qosPool:         NewWeightedRoundRobin(filteredInstances, weights),
		explorationRate: 1 - proxy.qosProbabilityThreshold,
		step:            1,
		qosSuccessRate:  0.0,
	}

	return qosPool
}

func (proxy *QEdgeProxy) updateQoSPools() {
	for _, service := range proxy.infrastructure.Services {
		qosPool, exists := proxy.qosPools[service.Name]
		if !exists {
			// initQoSPool should create qosPool.qosPool and add all service instances with any initial weights
			qosPool = proxy.initQoSPool(service)
			if qosPool == nil {
				continue
			}
			proxy.qosPools[service.Name] = qosPool
		}

		qosPool.mutex.Lock()
		defer qosPool.mutex.Unlock()

		rho := proxy.qosProbabilityThreshold // QoS target
		epsilon := qosPool.explorationRate   // exploration budget ε
		eta := proxy.scoreSmoothing          // smoothing > 0
		if eta <= 0 {
			eta = 1e-3
		}

		// ---------- Step 1 bootstrap: prune obviously infeasible, uniform init ----------
		if qosPool.step == 1 {
			bestExpectedLatency := math.MaxFloat32
			for _, instance := range service.Instances {
				lats := proxy.processingLatencies[instance.Id]
				if len(lats) == 0 {
					log.Printf("Step %d. No processing latencies for instance %s in service %s",
						qosPool.step, instance.Id, service.Name)
					continue
				}
				//percentileLatency := getLatencyRecordsPercentile(lats, proxy.qosProbabilityThreshold*100)
				percentileLatency := getLatencyRecordsPercentile(lats, (1-proxy.qosProbabilityThreshold)*100)
				if percentileLatency < bestExpectedLatency {
					bestExpectedLatency = percentileLatency
				}
			}

			log.Printf("Best expected processing latency for service %s: %.2f", service.Name, bestExpectedLatency)

			// prune instances that can’t possibly meet τ (d + best s > τ)
			for _, instance := range service.Instances {
				netLat := proxy.infrastructure.NodeLatencies[instance.HostNodeId]
				if netLat+int64(bestExpectedLatency) > service.MaxLatency {
					if qosPool.qosPool.ContainsItem(instance.Id) {
						qosPool.qosPool.Remove(instance.Id)
						log.Printf("Step %d. Removed instance %s from global QoS pool of service %s (latency bound)",
							qosPool.step, instance.Id, service.Name)
					}
				}
			}
			// uniform init over remaining items
			items := qosPool.qosPool.GetItems()
			if len(items) > 0 {
				w := make([]float64, len(items))
				for i := range w {
					w[i] = 1.0 / float64(len(items))
				}
				qosPool.qosPool.SetWeights(w)
			}
		} else {
			// ---------- Regular step: compute KDE p, scores, and budgeted weights in a single global pool ----------
			items := qosPool.qosPool.GetItems()
			if len(items) == 0 {
				qosPool.step++
				continue
			}

			// 1) Estimate QoS probabilities p_m for all instances in the global pool
			pvals := make([]float64, len(items))
			isExploit := make([]bool, len(items)) // p>=rho
			for i, id := range items {
				inst := getInstanceById(service.Instances, id)
				lats := proxy.latencies[inst.Id]
				if proxy.cooldowns[id].After(time.Now()) {
					pvals[i] = 0.0
				} else if len(lats) == 0 {
					log.Printf("Step %d. No processing latencies for instance %s in service %s",
						qosPool.step, inst.Id, service.Name)
					// remove if needed
					pvals[i] = rho - 0.01
				} else {
					pvals[i] = estimateQoSProbability(lats, float64(service.MaxLatency))
				}
				isExploit[i] = (pvals[i] >= rho)
			}

			log.Printf("QoS probabilities: %s\n", printQoSProbabilities(items, pvals))

			// 2) Compute scores per group
			//    Exploit: sE = (p - rho) + eta   (only for p>=rho)
			//    Explore: sX = p + eta           (only for p<rho)
			expScores := make([]float64, len(items))
			explScores := make([]float64, len(items))
			var sumExp, sumExpl float64
			for i := range items {
				if isExploit[i] {
					s := (pvals[i] - rho) + eta
					if s < eta { // safety, though should not happen with p>=rho
						s = eta
					}
					expScores[i] = s
					sumExp += s
				} else {
					s := pvals[i] + eta
					explScores[i] = s
					sumExpl += s
				}
			}

			log.Printf("Exploit scores: %s\n", printScores(items, expScores))
			log.Printf("Explore scores: %s\n", printScores(items, explScores))

			// 3) Budgets with empty-group fallbacks
			budgetE := 1.0 - epsilon
			budgetX := epsilon
			if sumExp == 0 && sumExpl > 0 {
				// no exploiters: send all mass to exploration
				budgetE, budgetX = 0, 1
			}
			if sumExpl == 0 && sumExp > 0 {
				// nothing to explore: send all mass to exploitation
				budgetE, budgetX = 1, 0
			}

			// 4) Normalize within each group and write combined global weights
			out := make([]float64, len(items))
			for i := range items {
				if isExploit[i] {
					if sumExp > 0 && budgetE > 0 {
						out[i] = budgetE * (expScores[i] / sumExp)
					} else {
						out[i] = 0
					}
				} else {
					if sumExpl > 0 && budgetX > 0 {
						out[i] = budgetX * (explScores[i] / sumExpl)
					} else {
						out[i] = 0
					}
				}
			}
			qosPool.qosPool.SetWeights(out)
		}

		// Log the global pool
		log.Printf("Step %d. Updated global QoS pool for service %s:\n\t%s",
			qosPool.step, service.Name, printQosPool(qosPool.qosPool))

		// QoS success trend (NOTE: this currently uses all instances; if needed, filter by service)
		latestQosSucessRate := getQosSuccessRate(proxy.latencies, float64(service.MaxLatency))
		log.Printf("Step %d. Latest QoS success rate for service %s: %.3f",
			qosPool.step, service.Name, latestQosSucessRate)

		// ε update (decay on improvement, reset on degradation)
		if latestQosSucessRate > qosPool.qosSuccessRate {
			if qosPool.explorationRate > proxy.explorationDecay {
				qosPool.explorationRate -= proxy.explorationDecay
			}
		} else {
			qosPool.explorationRate = 1 - proxy.qosProbabilityThreshold
		}
		qosPool.qosSuccessRate = latestQosSucessRate

		qosPool.step++
	}
}

func printQoSProbabilities(ids []string, pvals []float64) string {
	s := ""
	for i, id := range ids {
		s += fmt.Sprintf("%s:%.3f ", id, pvals[i])
	}
	return s
}

func printScores(ids []string, scores []float64) string {
	s := ""
	for i, id := range ids {
		s += fmt.Sprintf("%s:%.3f ", id, scores[i])
	}
	return s
}
