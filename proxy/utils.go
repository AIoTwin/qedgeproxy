package proxy

import (
	"fmt"
	"io/ioutil"
	"log"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/aclements/go-moremath/stats"
	"github.com/go-ping/ping"
)

type LatencyRecord struct {
	Timestamp time.Time
	Latency   int
}

func pingAverage(ip string, count int) (float64, error) {
	pinger, err := ping.NewPinger(ip)
	if err != nil {
		return 0, err
	}
	pinger.Count = count
	pinger.Timeout = time.Second * 5
	pinger.SetPrivileged(true)

	err = pinger.Run()
	if err != nil {
		return 0, err
	}

	stats := pinger.Statistics()
	if stats.PacketsRecv == 0 {
		return 0, fmt.Errorf("no packets received")
	}

	return stats.AvgRtt.Seconds() * 1000, nil
}

func pingHost(hostUrl string, timeoutS int) int64 {
	start := time.Now()
	client := &http.Client{
		Timeout: time.Duration(timeoutS) * time.Second, // Set the timeout duration
	}

	request, err := http.NewRequest("GET", hostUrl, nil)
	if err != nil {
		log.Println("GO: Error creating GET request:", err.Error())
		return -1
	}

	response, err := client.Do(request)
	if err != nil {
		log.Println("GO: Error sending GET request:", err.Error())
		return -1
	}
	defer response.Body.Close()

	// Read the response body
	_, err = ioutil.ReadAll(response.Body)
	if err != nil {
		log.Println("GO: Error reading response body:", err.Error())
		return -1
	}

	//log.Println("GO: Host", hostUrl, "pinged! Result", time.Since(start))

	return time.Since(start).Milliseconds()
}

func maxFromValues(values []float64) float64 {
	maxVal := values[0]
	for _, v := range values {
		if v > maxVal {
			maxVal = v
		}
	}
	return maxVal
}

func extractInstanceDataFromTopic(topic string) (string, string, string, error) {
	// Define a regex pattern to extract the service name and instance ID
	pattern := `^changes/node/([^/]+)/service/([^/]+)/instance/([^/]+)$`
	re := regexp.MustCompile(pattern)

	// Match the topic against the pattern
	matches := re.FindStringSubmatch(topic)
	if len(matches) != 4 {
		return "", "", "", fmt.Errorf("invalid topic structure: %s", topic)
	}

	// Extract service name and instance ID from matches
	nodeId := matches[1]
	serviceName := matches[2]
	instanceID := matches[3]

	return nodeId, serviceName, instanceID, nil
}

func alignToNextInterval(interval time.Duration) time.Time {
	now := time.Now()
	next := now.Truncate(interval).Add(interval)
	return next
}

func waitUntil(t time.Time) {
	time.Sleep(time.Until(t))
}

func removeFromSlice(slice []string, item string) []string {
	for i, v := range slice {
		if v == item {
			return append(slice[:i], slice[i+1:]...)
		}
	}
	return slice
}

func normalizeWeights(weights []float64) []float64 {
	sum := 0.0
	for _, w := range weights {
		sum += w
	}
	if sum == 0 {
		return weights // Avoid division by zero
	}
	for i := range weights {
		weights[i] /= sum
	}
	return weights
}

func printQosPool(qosPool *WeightedRoundRobin[string]) string {
	items := qosPool.GetItems()
	weights := qosPool.GetWeights()

	printString := "{"
	for i, item := range items {
		printString += fmt.Sprintf("%s: %.2f", item, weights[i])
		if i < len(items)-1 {
			printString += ", "
		}
	}
	printString += "}"

	return printString
}

// Percentile returns the p-th percentile (0 <= percentile <= 100)
func getLatencyRecordsPercentile(records []LatencyRecord, percentile float64) float64 {
	if len(records) == 0 {
		return 0
	}
	if percentile <= 0 {
		return float64(minLatency(records))
	}
	if percentile >= 100 {
		return float64(maxLatency(records))
	}

	// Extract latencies
	latencies := make([]int, len(records))
	for i, rec := range records {
		latencies[i] = rec.Latency
	}

	// Sort latencies
	sort.Ints(latencies)

	// Compute index and interpolate
	pos := (percentile / 100) * float64(len(latencies)-1)
	lower := int(pos)
	upper := lower + 1
	weight := pos - float64(lower)

	if upper >= len(latencies) {
		return float64(latencies[lower])
	}

	return float64(latencies[lower])*(1-weight) + float64(latencies[upper])*weight
}

// Helper functions for min/max latency
func minLatency(records []LatencyRecord) int {
	min := records[0].Latency
	for _, rec := range records {
		if rec.Latency < min {
			min = rec.Latency
		}
	}
	return min
}

func maxLatency(records []LatencyRecord) int {
	max := records[0].Latency
	for _, rec := range records {
		if rec.Latency > max {
			max = rec.Latency
		}
	}
	return max
}

func estimateQoSProbability(latencyRecords []LatencyRecord, maxLatency float64) float64 {
	if len(latencyRecords) == 0 {
		return -1
	}

	// Extract latencies as float64
	latencies := extractLatencies(latencyRecords)

	// Filter recent latencies
	estimationWindow, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_ESTIMATION_WINDOW"), 10, 64)
	recentLatencies := extractLatencies(filterRecentLatencies(latencyRecords, time.Duration(estimationWindow)*time.Second))
	if len(recentLatencies) > 0 {
		latencies = recentLatencies
	}

	if len(latencies) == 0 {
		return -1
	}

	// Sort latencies for KDE computation
	sort.Float64s(latencies)

	// Compute KDE from samples
	kde := stats.KDE{
		Sample: stats.Sample{
			Xs:     latencies,
			Sorted: true,
		},
		Kernel:    stats.GaussianKernel,
		Bandwidth: 0.0,
	}

	// Compute probability P(latency ≤ maxLatency) using CDF
	probability := kde.CDF(maxLatency)

	return probability
}

func getQosSuccessRate(latencies map[string][]LatencyRecord, maxLatency float64) float64 {
	successCount := 0
	totalCount := 0
	for _, latencyRecords := range latencies {
		if len(latencyRecords) == 0 {
			continue
		}

		// Extract latencies as float64
		latencies := extractLatencies(latencyRecords)

		// Filter recent latencies (if any)
		estimationWindow, _ := strconv.ParseInt(os.Getenv("QEDGEPROXY_ESTIMATION_WINDOW"), 10, 64)
		recentLatencies := extractLatencies(filterRecentLatencies(latencyRecords, time.Duration(estimationWindow)*time.Second))
		if len(recentLatencies) > 0 {
			latencies = recentLatencies
		}

		if len(latencies) == 0 {
			return -1
		}

		for _, v := range latencies {
			if v <= maxLatency {
				successCount++
			}
		}

		totalCount += len(latencies)
	}

	return float64(successCount) / float64(totalCount)
}

func getInstanceById(instances []*ServiceInstance, instanceId string) *ServiceInstance {
	for _, instance := range instances {
		if instance.Id == instanceId {
			return instance
		}
	}
	return nil
}

// extractLatencies converts LatencyRecord to a slice of float64 latencies
func extractLatencies(records []LatencyRecord) []float64 {
	latencies := make([]float64, len(records))
	for i, record := range records {
		latencies[i] = float64(record.Latency)
	}
	return latencies
}

// filterRecentLatencies returns latencies in the last `duration`
func filterRecentLatencies(records []LatencyRecord, duration time.Duration) []LatencyRecord {
	threshold := time.Now().Add(-duration)
	var recent []LatencyRecord
	for _, record := range records {
		if record.Timestamp.After(threshold) {
			recent = append(recent, record)
		}
	}
	return recent
}

func getenvDefault(k, def string) string {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	return v
}
