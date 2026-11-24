package eval

import (
	"bytes"
	"fmt"
	"io"

	"github.com/parquet-go/parquet-go"
)

// mmluProRow is a row of TIGER-Lab/MMLU-Pro's test parquet, the columns the
// sampler reads.
type mmluProRow struct {
	QuestionID  int64    `parquet:"question_id"`
	Question    string   `parquet:"question"`
	Options     []string `parquet:"options,list"`
	Answer      string   `parquet:"answer"`
	AnswerIndex int64    `parquet:"answer_index"`
	Category    string   `parquet:"category"`
}

// humanEvalBaseRow is a row of openai/openai_humaneval's test parquet.
type humanEvalBaseRow struct {
	TaskID     string `parquet:"task_id"`
	Prompt     string `parquet:"prompt"`
	EntryPoint string `parquet:"entry_point"`
	Test       string `parquet:"test"`
}

// readParquet reads every row of a parquet file held in memory into T.
func readParquet[T any](raw []byte) ([]T, error) {
	f, err := parquet.OpenFile(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		return nil, fmt.Errorf("parquet: %w", err)
	}
	r := parquet.NewGenericReader[T](f)
	defer r.Close()
	rows := make([]T, 0, r.NumRows())
	buf := make([]T, 256)
	for {
		n, err := r.Read(buf)
		rows = append(rows, buf[:n]...)
		if err == io.EOF {
			return rows, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parquet: %w", err)
		}
	}
}
