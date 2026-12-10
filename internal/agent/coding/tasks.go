package coding

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	llms "github.com/aholstenson/llms-go"
)

// Task represents a single item on the agent's internal todo list.
type Task struct {
	ID          string `json:"id"`
	Description string `json:"description"`
	Status      string `json:"status"` // one of taskStatuses
}

// taskStatuses are the statuses a task can have, in the spelling stored in the
// agent state and shown in the list.
var taskStatuses = []string{"todo", "in_progress", "completed", "failed"}

// taskStatusAliases are other words models use for a status. Models reach for
// "done" or "pending" often enough that refusing them only costs a retry, and
// each of these means one status without doubt. A word that could mean two,
// such as "blocked" or "skipped", is not here and is refused.
var taskStatusAliases = map[string]string{
	"pending":     "todo",
	"not_started": "todo",
	"open":        "todo",
	"started":     "in_progress",
	"doing":       "in_progress",
	"active":      "in_progress",
	"inprogress":  "in_progress",
	"done":        "completed",
	"complete":    "completed",
	"finished":    "completed",
	"fail":        "failed",
}

// normalizeTaskStatus returns the stored spelling of status. Case, spaces and
// dashes are ignored, so "In Progress" and "in-progress" are in_progress.
func normalizeTaskStatus(status string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(status))
	key = strings.NewReplacer("-", "_", " ", "_").Replace(key)
	if slices.Contains(taskStatuses, key) {
		return key, nil
	}
	if canonical, ok := taskStatusAliases[key]; ok {
		return canonical, nil
	}
	return "", fmt.Errorf("invalid status %q; use one of: %s", status, strings.Join(taskStatuses, ", "))
}

// TaskList holds the thread-safe list of internal tasks/todos for the agent.
type TaskList struct {
	mu     sync.Mutex
	tasks  []Task
	nextID int
}

// NewTaskList creates and initializes a new TaskList.
func NewTaskList() *TaskList {
	return &TaskList{
		tasks:  make([]Task, 0),
		nextID: 1,
	}
}

// Add appends a new task to the list and returns it.
func (l *TaskList) Add(description string) Task {
	return l.AddAll([]string{description})[0]
}

// AddAll appends a task for each description, in order, and returns them. The
// tasks get consecutive IDs, because no other add can come between them.
func (l *TaskList) AddAll(descriptions []string) []Task {
	l.mu.Lock()
	defer l.mu.Unlock()

	added := make([]Task, 0, len(descriptions))
	for _, description := range descriptions {
		task := Task{
			ID:          strconv.Itoa(l.nextID),
			Description: description,
			Status:      "todo",
		}
		l.nextID++
		l.tasks = append(l.tasks, task)
		added = append(added, task)
	}
	return added
}

// Update updates an existing task's status and/or description and returns the updated task.
func (l *TaskList) Update(id string, status string, description *string) (Task, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	for i, t := range l.tasks {
		if t.ID == id {
			if status != "" {
				l.tasks[i].Status = status
			}
			if description != nil {
				l.tasks[i].Description = *description
			}
			return l.tasks[i], nil
		}
	}
	return Task{}, fmt.Errorf("task with ID %s not found", id)
}

// List returns a copied slice of the internal tasks to avoid race conditions.
func (l *TaskList) List() []Task {
	l.mu.Lock()
	defer l.mu.Unlock()

	copied := make([]Task, len(l.tasks))
	copy(copied, l.tasks)
	return copied
}

func formatTaskList(tasks []Task) string {
	if len(tasks) == 0 {
		return "Internal task list is empty."
	}
	var sb strings.Builder
	sb.WriteString("Internal Task List:\n")
	for _, t := range tasks {
		sb.WriteString(fmt.Sprintf("- [%s] ID %s: %s\n", t.Status, t.ID, t.Description))
	}
	return sb.String()
}

// add_task tool

// AddTaskInput takes one task or a whole plan. A plan is usually written at
// once, and one call per step would spend a model step on each before any work
// starts.
type AddTaskInput struct {
	Description  string   `json:"description,omitempty" jsonschema:"description=One task to add."`
	Descriptions []string `json:"descriptions,omitempty" jsonschema:"description=Several tasks to add at once, in order, such as the steps of a plan."`
}

type AddTaskOutput struct {
	Message string
}

type addTaskTool struct {
	toolkit *CodingToolkit
}

func (t *addTaskTool) Name() string { return "add_task" }
func (t *addTaskTool) Description() string {
	return "Add tasks to your internal task list: one with description, or a whole plan at once with descriptions. New tasks start as todo. This tool is strictly internal, and the user cannot see it or its results. Use it to plan, track, and manage your progress through complex jobs."
}
func (t *addTaskTool) Schema() *AddTaskInput { return &AddTaskInput{} }
func (t *addTaskTool) Execute(ctx context.Context, input *AddTaskInput) (*AddTaskOutput, error) {
	var descriptions []string
	if input.Description != "" {
		descriptions = append(descriptions, input.Description)
	}
	descriptions = append(descriptions, input.Descriptions...)
	if len(descriptions) == 0 {
		return nil, fmt.Errorf("give a task in description, or several in descriptions")
	}
	// A blank entry refuses the whole call, so a retry does not add the
	// other tasks a second time.
	for i, d := range descriptions {
		if strings.TrimSpace(d) == "" {
			return nil, fmt.Errorf("task %d of %d has an empty description; nothing was added", i+1, len(descriptions))
		}
	}

	added := t.toolkit.tasks.AddAll(descriptions)
	var msg string
	if len(added) == 1 {
		msg = fmt.Sprintf("Added task ID %s: %q.", added[0].ID, added[0].Description)
	} else {
		msg = fmt.Sprintf("Added %d tasks, IDs %s to %s.", len(added), added[0].ID, added[len(added)-1].ID)
	}
	msg += "\n\n" + formatTaskList(t.toolkit.tasks.List())
	return &AddTaskOutput{Message: msg}, nil
}
func (t *addTaskTool) Render(o *AddTaskOutput) llms.ToolResult {
	return llms.TextToolResult(o.Message)
}

// update_task tool

type UpdateTaskInput struct {
	ID          string  `json:"id" jsonschema:"description=The ID of the task to update (e.g. '1'). This is completely internal and invisible to the user."`
	Status      string  `json:"status,omitempty" jsonschema:"enum=todo,enum=in_progress,enum=completed,enum=failed,description=The new status of the task: todo, in_progress, completed (finished) or failed. Omit it to change only the description."`
	Description *string `json:"description,omitempty" jsonschema:"description=Optional new description for the task. This is completely internal and invisible to the user."`
}

type UpdateTaskOutput struct {
	Message string
}

type updateTaskTool struct {
	toolkit *CodingToolkit
}

func (t *updateTaskTool) Name() string { return "update_task" }
func (t *updateTaskTool) Description() string {
	return "Update the status and/or description of an existing task on your internal task list. Set status to in_progress when you start a task and to completed when it is finished. This tool is strictly internal, and the user cannot see it or its results."
}
func (t *updateTaskTool) Schema() *UpdateTaskInput { return &UpdateTaskInput{} }
func (t *updateTaskTool) Execute(ctx context.Context, input *UpdateTaskInput) (*UpdateTaskOutput, error) {
	if input.ID == "" {
		return nil, fmt.Errorf("task ID cannot be empty")
	}
	if input.Status == "" && input.Description == nil {
		return nil, fmt.Errorf("nothing to update; give a status, a description or both")
	}
	status := ""
	if input.Status != "" {
		var err error
		if status, err = normalizeTaskStatus(input.Status); err != nil {
			return nil, err
		}
	}
	task, err := t.toolkit.tasks.Update(input.ID, status, input.Description)
	if err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("Updated task ID %s to status %q.\n\n%s", task.ID, task.Status, formatTaskList(t.toolkit.tasks.List()))
	return &UpdateTaskOutput{Message: msg}, nil
}
func (t *updateTaskTool) Render(o *UpdateTaskOutput) llms.ToolResult {
	return llms.TextToolResult(o.Message)
}

// list_tasks tool

type ListTasksInput struct {
	// Empty struct as list_tasks requires no arguments.
}

type ListTasksOutput struct {
	Message string
}

type listTasksTool struct {
	toolkit *CodingToolkit
}

func (t *listTasksTool) Name() string { return "list_tasks" }
func (t *listTasksTool) Description() string {
	return "List all tasks in your internal task list. This tool is strictly internal, and the user cannot see it or its results. Use it to keep track of your internal planning."
}
func (t *listTasksTool) Schema() *ListTasksInput { return &ListTasksInput{} }
func (t *listTasksTool) Execute(ctx context.Context, input *ListTasksInput) (*ListTasksOutput, error) {
	msg := formatTaskList(t.toolkit.tasks.List())
	return &ListTasksOutput{Message: msg}, nil
}
func (t *listTasksTool) Render(o *ListTasksOutput) llms.ToolResult {
	return llms.TextToolResult(o.Message)
}
